-- ============================================================================
-- Alkemio core — unified domain schema (design draft v1)
-- PostgreSQL 18.6; the resulting schema and declarations after applying all migrations.
--
-- Derived from the usage-first model.
-- Decisions assumed: user vocabulary (space/stage/post/room),
-- unlimited depth, live-edited bodies outside Postgres, one DB authorization
-- algebra (authz-v0.1), one attribute registry.
--
-- Layout:
--   1. spine + type config + registry
--   2. attributes / choice sets / labels
--   3. profile, files, links
--   4. actors
--   5. space, post, document, room, references
--   6. authorization
--   7. membership requests, share links
--   8. templates
--   9. licensing
--  10. activity / notification / outbox / audit / push
--  11. guards (triggers) and helper functions
--  12. seed: entity types, hierarchy, post kinds, core attribute types
-- ============================================================================

CREATE EXTENSION IF NOT EXISTS pgcrypto;

-- Contributors use primary-strength Unicode root ordering.
CREATE COLLATION public.alkemio_name_primary (provider=icu, locale='und-u-ks-level1', deterministic=true);

-- ----------------------------------------------------------------------------
-- 1. SPINE, TYPE CONFIG, REGISTRY
-- ----------------------------------------------------------------------------


-- authz-v0.1 typed vocabulary and pure declaration validators.
-- Enum membership supplies vocabulary only: no Held, entity wrapper, edge,
-- predicate, default, policy or physical binding is installed by these types.
-- Dynamic source table-kind and platform:<role>:<privilege> fact names require
-- explicit source data/lowering; their finite values are not guessed here.

-- Labels = db/seed/types/vocab-authz_entity_type.tsv.
-- A deleted space is relocated under this umbrella node with its content; no grant, inheritance or implication row names it.
CREATE TYPE public.authz_entity_type AS ENUM (
  'platform','user','organization','virtual_contributor','service_actor','guest','parked_actor','account','space',
  'post','document','room','template','tombstone','membership_request','innovation_pack','innovation_hub','forum',
  'forum_category','knowledge_base','ai_persona','messaging','ai_server','licensing','anonymous','tombstones'
);

-- Labels = db/seed/types/vocab-authz_entity_kind.tsv (task_board added).
CREATE TYPE public.authz_entity_kind AS ENUM (
  'vc','assistant','service','bot','space','post','document','guidelines','response_default','classification',
  'comments','updates','direct','group','text','link','cta','gallery','poll','event','contributors','spaces','task',
  'form','form_response','excalidraw','richtext','office_text','office_sheet','office_slides','office_drawing',
  'pdf','membership_application','membership_invitation','platform_invitation','membership_offer','task_board'
);

-- Labels = db/seed/rules-vocab/vocab-authz_relation.tsv.
CREATE TYPE public.authz_relation AS ENUM (
  'admin','associate','audit-reader','content-full-access','feature-beta-tester',
  'feature-organization-creator','feature-vc-campaign','feature-virtual-assistant','guest-contributor',
  'guest-viewer','invitee','inviter','lead','license-manager','member','operations-admin','owner','resource-admin',
  'roles-admin','settings-admin','spaces-reader','support','users-admin'
);

-- Raw-role admission is an explicit subset of the SAME algebra enum.
-- Canonical CAR roles and retained source roles are admitted here. The legacy import
-- lowered recognized legacy source strings before this typed boundary.
-- Labels = db/seed/rules-vocab/vocab-authz_credential_role.tsv.
CREATE DOMAIN public.authz_credential_role AS public.authz_relation
  CHECK (VALUE IN (
    'admin','associate','audit-reader','content-full-access','feature-beta-tester',
    'feature-organization-creator','feature-vc-campaign','feature-virtual-assistant','guest-contributor',
    'guest-viewer','invitee','inviter','lead','license-manager','member','operations-admin','owner',
    'resource-admin','roles-admin','settings-admin','spaces-reader','support','users-admin'
  ));

-- Labels = db/seed/rules-vocab/vocab-authz_edge_name.tsv (space added).
CREATE TYPE public.authz_edge_name AS ENUM (
  'auth_source','creator','root','ancestors','parent_spaces','space_terminal','lineage',
  'visibility_parent_alternatives','combined_stop','forum','host','account','host_community','applicant',
  'invited_account','invitation_account','member_space','associate_org','trusted_org','space',
  'content_terminal',
  'lead_space','hosted_space',
  'platform_child' -- grants inside a deleted space's subtree end
);

-- Labels = db/seed/rules-vocab/vocab-authz_fact_name.tsv (response_readers and promote added;
-- task_board removed).
CREATE TYPE public.authz_fact_name AS ENUM (
  'visibility','parent_rights_policy','discussion_privacy','allow_subspaces','allow_callouts','inherit_membership',
  'allow_platform_support_as_admin','membership_policy','subspace_invites','allow_guests','who_may_read',
  'contents_visible','draft_filter','content_update','comments_enabled','lifecycle_state',
  'response_readers','promote',
  'contact', -- who may start a conversation, the one copy
  'email_contact', -- the user e-mail consent, default false
  'archived' -- a forum category the forum no longer lists, default false
);

-- authz_fact_binding is dropped; entity_fact is the single carrier of rule-read facts.
-- This vocabulary installs no policy rows.
-- Enum membership declares a question, never a grant or an implication.
-- Bare SELF (lifecycle subject check) and DENY (internal field refusal) are
-- control sentinels, not privileges. DOCUMENT_INIT has no longer-name alias.
-- LICENSE_RESET is retained;
-- no grant, implication or exclusion is installed for it.
-- For the two directory-list questions, holder-set preservation and
-- typed target ownership belong to declaration/caller lowering, not this enum.
-- PLATFORM_SUPPORT_ORG_MEMBERSHIP is
-- for the single organization Community-tab gate.
-- The distinct enum label does not implement or generalize that exception.
-- Labels = db/seed/rules-vocab/vocab-authz_privilege.tsv (FULL_CONTROL removed, a room admin holds the ordinary privileges;
-- the RECEIVE_NOTIFICATIONS* values removed, recipients are application code).
CREATE TYPE public.authz_privilege AS ENUM (
  'ACCESS_INTERACTIVE_GUIDANCE','ACCESS_VIRTUAL_ASSISTANT','ACCOUNT_LICENSE_MANAGE','ACTOR_API_KEY_MINT','APPLY','ASSIGN',
  'ASSIGN_VC_FROM_ACCOUNT','CONTRIBUTE','CREATE','CREATE_CALLOUT','CREATE_INNOVATION_HUB','CREATE_INNOVATION_PACK',
  'CREATE_MESSAGE','CREATE_MESSAGE_REACTION','CREATE_MESSAGE_REPLY','CREATE_ORGANIZATION','CREATE_SPACE',
  'CREATE_SUBSPACE','CREATE_VIRTUAL','DELETE','DELETE_MESSAGE','DELETE_ORGANIZATION',
  'FEATURE_ROLE_ASSIGN','FEATURE_ROLE_HOLDERS_READ','FILE_DELETE','FILE_UPLOAD','GRANT',
  'INVITE','JOIN','MOVE','MOVE_POST',
  'MOVE_TASK','PARK_ACTOR_SCRUB','PLATFORM_AUDIT_READ','PLATFORM_CONTENT_FULL_ACCESS','PLATFORM_FORUM_MANAGE',
  'PLATFORM_LICENSING_LISTS_READ','PLATFORM_LIST_INNOVATION_HUBS','PLATFORM_LIST_INNOVATION_PACKS',
  'PLATFORM_LIST_ORGANIZATIONS','PLATFORM_LIST_SPACES','PLATFORM_LIST_USERS','PLATFORM_LIST_VIRTUAL_CONTRIBUTORS',
  'PLATFORM_OPERATIONS_ADMIN','PLATFORM_PROMOTE_MANAGE','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLE_HOLDERS_READ',
  'PLATFORM_SECOND_FACTOR_RESET','PLATFORM_SECTION_AUTHORIZATION',
  'PLATFORM_SECTION_AUTHORIZATION_POLICIES','PLATFORM_SECTION_ORGANIZATIONS','PLATFORM_SECTION_SPACES',
  'PLATFORM_SECTION_TRANSFER','PLATFORM_SECTION_USERS','PLATFORM_SETTINGS_ADMIN','PLATFORM_SUPPORT_LISTS_READ',
  'PLATFORM_SUPPORT_ORG_MEMBERSHIP','PLATFORM_SUPPORT_ORG_RESOURCES','PLATFORM_USERS_ADMIN','PUBLIC_SHARE','READ',
  'READ_ACTOR_ACCOUNT','READ_LICENSE','READ_META','READ_ORGANIZATION_DETAILS','READ_RESPONSES','READ_USERS','READ_USER_AUTHENTICATION','READ_USER_PII','READ_USER_SETTINGS',
  'REQUEST_ORGANIZATION_VERIFICATION',
  'ROLESET_ENTRY_ROLE_ASSIGN_ORGANIZATION','ROLESET_ENTRY_ROLE_INVITE_ACCEPT','SELF_ACCEPT','SELF_DECLINE',
  'SELF_LEAVE','SELF_WITHDRAW','SEND_CONTACT_MESSAGE','SET_SERVICE_PROFILE','TRANSFER_RESOURCE_ACCEPT','TRANSFER_RESOURCE_OFFER','UPDATE',
  'UPDATE_CALLOUT_PUBLISHER','UPDATE_CONTENT','UPDATE_INNOVATION_FLOW','UPDATE_NAMEID','VERIFY_ORGANIZATION'
);


CREATE TYPE public.authz_resource_mode AS ENUM ('self','exact','edge','any');
-- Labels = db/seed/rules-vocab/vocab-authz_subject_match.tsv.
CREATE TYPE public.authz_subject_match AS ENUM (
  'held','identity','audience'
);
-- Labels = db/seed/rules-vocab/vocab-authz_criterion_view.tsv.
CREATE TYPE public.authz_criterion_view AS ENUM (
  'direct'
);
CREATE TYPE public.authz_value_kind AS ENUM ('boolean','number','string');
CREATE TYPE public.authz_scalar AS (
  kind public.authz_value_kind,
  boolean_value boolean,
  number_value numeric,
  string_value text
);
CREATE FUNCTION public.authz_scalar_valid(p_value public.authz_scalar)
RETURNS boolean LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT COALESCE(CASE (p_value).kind
    WHEN 'boolean' THEN (p_value).boolean_value IS NOT NULL
      AND (p_value).number_value IS NULL AND (p_value).string_value IS NULL
    WHEN 'number' THEN (p_value).number_value IS NOT NULL
      AND (p_value).number_value NOT IN ('NaN'::numeric,'Infinity'::numeric,'-Infinity'::numeric)
      AND (p_value).boolean_value IS NULL AND (p_value).string_value IS NULL
    WHEN 'string' THEN (p_value).string_value IS NOT NULL
      AND (p_value).boolean_value IS NULL AND (p_value).number_value IS NULL
    ELSE false END,false)
$$;

CREATE FUNCTION public.authz_predicate_values_valid(p_values public.authz_scalar[])
RETURNS boolean LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT COALESCE(array_ndims(p_values)=1 AND cardinality(p_values)>0
    AND NOT EXISTS (SELECT FROM generate_subscripts(p_values,1) i
      WHERE NOT public.authz_scalar_valid(p_values[i])
        OR (p_values[i]).kind IS DISTINCT FROM (p_values[array_lower(p_values,1)]).kind),false)
$$;


-- Issued carrier types; conversion ALTER blocks are not installed.
-- CAR's former '*' is an explicit selector, never a null entity type.
-- The same representation serves declaration lookup for a wildcard selector;
-- actual actor lookup constructs an exact selector from its typed entity type.
CREATE TYPE public.authz_actor_match AS ENUM ('any','exact');
CREATE TYPE public.authz_actor_selector AS (
  mode public.authz_actor_match,
  entity_type public.authz_entity_type
);

CREATE FUNCTION public.authz_actor_selector_valid(p_selector public.authz_actor_selector)
RETURNS boolean LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT COALESCE(CASE (p_selector).mode
    WHEN 'any' THEN (p_selector).entity_type IS NULL
    WHEN 'exact' THEN (p_selector).entity_type IS NOT NULL
    ELSE false END,false)
$$;CREATE TYPE public.authz_content_marker AS ENUM ('document_draft','private_response');
-- authz_response_read_mode is dropped.
-- Deferred minima are coupled to permanent parent ownership, not a separate mode.
CREATE TYPE public.authz_count_scope AS ENUM ('actor_type','role');
CREATE TYPE public.authz_holder_floor AS ENUM ('immediate','deferred_parent');
-- Labels = db/seed/rules-vocab/vocab-authz_entry_mode.tsv.
CREATE TYPE public.authz_entry_mode AS ENUM (
  'join','apply','invite'
);CREATE TYPE public.authz_invitation_target_binding AS ENUM ('none','organization_space_invitation');CREATE TYPE public.authz_direct_grant_new_holder AS ENUM
  ('subspace_only','same_account_at_root','never');-- Candidate identity is explicit; NULL is only the absent email UUID.
CREATE TYPE public.authz_membership_invite_target_kind AS ENUM ('actor','email');
CREATE TYPE public.authz_membership_invite_candidate AS (
  resource uuid,
  target_kind public.authz_membership_invite_target_kind,
  target uuid,
  roles public.authz_credential_role[]
);
CREATE TYPE public.authz_membership_invite_outcome AS ENUM (
  'SENT','ALREADY_MEMBER','ALREADY_INVITED','OPEN_APPLICATION',
  'NOT_ALLOWED','PARENT_NOT_AUTHORIZED','ROLE_LIMIT_REACHED',
  -- legacy resolver membership.ts:1722,1733,1928: distinct advisory outcomes.
  'ORGANIZATION_NOT_ACCEPTING_INVITATIONS',
  'ORGANIZATION_LEAD_ROLE_LIMIT_REACHED','EXTRA_ROLE_LIMIT_REACHED'
);
CREATE TYPE public.authz_membership_invite_gate AS (
  resource uuid,
  can_invite boolean
);
CREATE TYPE public.authz_membership_invite_answer AS (
  candidate_index bigint,
  resource uuid,
  target_kind public.authz_membership_invite_target_kind,
  target uuid,
  can_invite boolean,
  invite_admitted boolean,
  direct_allowed boolean,
  outcome public.authz_membership_invite_outcome
);-- Input is the actual scope; missing removal declaration
-- is a denial, not an invented privilege or a new declaration invariant.
CREATE TYPE public.authz_membership_role_change_kind AS ENUM ('add','remove');
CREATE TYPE public.authz_membership_role_change AS (
  role public.authz_credential_role,
  change public.authz_membership_role_change_kind,
  grant_privilege public.authz_privilege,
  grant_allowed boolean
);
CREATE TYPE public.authz_membership_role_placement AS (
  role public.authz_credential_role,
  allowed boolean
);
CREATE TYPE public.authz_audience AS ENUM ('anonymous','registered');
CREATE DOMAIN public.authz_agent_kind AS public.authz_entity_kind
  CHECK (VALUE IN ('vc','assistant','service','bot'));
CREATE TYPE public.authz_kind_audience AS (
  kind public.authz_entity_kind,
  audiences public.authz_audience[]
);-- Staged after the typed privilege vocabulary; canonical activation is composed
-- with the new entry and every consumer. JSON below is migration input only.
CREATE TYPE public.authz_delegation_mask AS (
  all_privileges boolean,
  privileges public.authz_privilege[],
  resources uuid[],
  reveal_performer boolean  -- Delegation: the application stamps the requester (true) or the actor acted for; the verdict ignores it
);

-- authz_space_permissions and its codecs are dropped (the switches are entity_fact rows);
-- post_read_order is dropped (one order vocabulary, authz_read_order_binding).
-- Labels = db/seed/types/vocab-authz_read_order_binding.tsv.
CREATE TYPE public.authz_read_order_binding AS ENUM (
  'ID','MANUAL','NEWEST','OLDEST','MOST_ACTIVE','ALPHABETICAL','CUSTOM'
);

CREATE TYPE public.post_read_request_values AS (
  key text,
  id uuid,
  parent uuid,
  stage uuid,
  kinds public.authz_entity_kind[],
  response_kinds public.authz_entity_kind[],
  tags text[],
  labels uuid[],
  mine boolean,
  ordering public.authz_read_order_binding,
  first integer,
  after_id uuid,
  after_sort_order integer,
  after_created_at timestamptz,
  after_last_message_at timestamptz
);

CREATE DOMAIN public.post_read_request AS public.post_read_request_values NOT NULL
CHECK (COALESCE(
  (VALUE).key IS NOT NULL
  AND ((VALUE).id IS NOT NULL OR (VALUE).parent IS NOT NULL)
  AND (VALUE).mine IS NOT NULL
  AND (VALUE).ordering IS NOT NULL
  AND (VALUE).first BETWEEN 0 AND 100
  AND (VALUE).after_id IS NOT NULL
  AND (VALUE).after_sort_order IS NOT NULL
  AND (VALUE).after_created_at IS NOT NULL
  AND (VALUE).after_last_message_at IS NOT NULL
  AND COALESCE(array_ndims((VALUE).kinds),1)=1
  AND COALESCE(array_ndims((VALUE).response_kinds),1)=1
  AND COALESCE(array_ndims((VALUE).tags),1)=1
  AND COALESCE(array_ndims((VALUE).labels),1)=1
  AND array_position((VALUE).kinds,NULL) IS NULL
  AND array_position((VALUE).response_kinds,NULL) IS NULL
  AND (VALUE).tags IS NOT NULL AND array_position((VALUE).tags,NULL) IS NULL
  AND (VALUE).labels IS NOT NULL AND array_position((VALUE).labels,NULL) IS NULL,
  false));

CREATE DOMAIN public.post_read_batch AS public.post_read_request[] NOT NULL
CHECK (COALESCE(array_ndims(VALUE),1)=1
  AND array_position(VALUE::public.post_read_request_values[],NULL::public.post_read_request_values) IS NULL);

-- One creation-rule shape; a row names a parent type or a context.
-- Labels = db/seed/types/vocab-authz_creation_context.tsv.
CREATE TYPE public.authz_creation_context AS ENUM (
  'standalone','content','response_default','callout_draft','template_draft','library_import','content_capture'
);
CREATE TYPE public.authz_creation_rule AS (
  kind public.authz_entity_kind,
  parent_type public.authz_entity_type,
  context public.authz_creation_context,
  privilege public.authz_privilege,
  source_privilege public.authz_privilege
);

CREATE FUNCTION public.authz_creation_rules_valid(p_rules public.authz_creation_rule[])
RETURNS boolean LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
 SELECT p_rules IS NOT NULL
   AND (cardinality(p_rules)=0 OR array_ndims(p_rules)=1)
   AND NOT EXISTS (SELECT FROM unnest(p_rules) r WHERE
     r.privilege IS NULL OR (r.parent_type IS NULL)=(r.context IS NULL)
     OR (r.context IS NOT NULL AND r.kind IS NOT NULL))
   AND NOT EXISTS (SELECT FROM unnest(p_rules) r
     GROUP BY r.kind,r.parent_type,r.context HAVING count(*)<>1)
$$;

CREATE TYPE public.authz_lifecycle_control AS ENUM ('read','self','privilege','system');

-- Closed compiled SDL/Boot/native paths.
-- Labels = db/seed/types/vocab-authz_read_field.tsv.
CREATE TYPE public.authz_read_field AS ENUM (
  'account','ancestors','closestReadable','space','homepage','activityScore','actorType','agents','associateCount',
  'associates','assistant_capabilities','audience','avatar','avatar.file.id','avatar.file.url','avatar.alt','banner','banner.file.id',
  'banner.file.url','banner.alt','settings.home_space.id','settings.email_contact','settings.user_contact','can','canCreate','capabilities','contactEmail',
  'createdAt','curated','depth','description','displayName','domain','email','engine','entitlements','entityType',
  'firstName','handle','homepages','host','hosted','hosted.agents','id','identityEmail','isContentPublic',
  'keywords','kind','knowledge','knowledgeContentsVisible','knowledgeDescription','knowledgeKind','lastName','leads','legalName','links',
  'location','memberCount','membership','memberships','modelCard','notificationPrefs','organizations','packs',
  'parent','phone','pinned','planAssignments','about','settings','skills','sortOrder','spaces','spacesLed',
  'spacesMemberOf','status','subdomain','subspaces','tagline','tags','templateCount','url','verification',
  'videoCallUrl','visuals','website','mime','size','card','role','uri','title','author','publisher','actor','alt',
  'apply','archive','createDocument','createPost','createSubspace','delete','file','homeSpace','home_space','email_contact','user_contact',
  'invite','join','manageMembers','manageTemplates','message','node','read','readActivity','readPII','update',
  'upload','avatar.file.mime','avatar.file.size','links.id','links.title','links.uri','links.description',
  'links.role','links.sortOrder','location.city','location.country','location.addressLine1','location.addressLine2',
  'location.stateOrProvince','location.postalCode','location.geoLocation','location.geoLocation.latitude',
  'location.geoLocation.longitude','location.lat','location.lng','city','country','addressLine1','addressLine2',
  'stateOrProvince','postalCode','geoLocation','latitude','longitude','lat','lng','guidelines','classifications',
  'applicationForm','stagePolicy','stages','currentStage','storage','originTemplate','listed','searchVisibility',
  'availableEvents','stage','columnPolicy','columns','labels','publishedAt','updatedAt','contentKind','content',
  'responseKind','responsePolicy','responseDefaults','responses','responseCount','commentsEnabled','room',
  'reactions','myReaction','parentPost','saveServiceAvailable','docType','contentVersion','contentFile','previewSettings',
  'preview','versions','updatePolicy','draftExpiresAt','editDeniedReason','attestations','scope',
  'provider','source','body','capturedAt','ready','documents','serviceProfile','isContactable','apiKeys',
  'credentialTypes','oidcProviders','admins','owners','config','knowledgeIngestedAt','pendingInvitations',
  'messageCount','lastMessageAt','members','isDirect','agent','facets','namespace','name','value','privileges',
  'total','emojis','myReactionEmoji','allowed','reactors','emoji','at','link','matchedPrefix','remainder','state',
  'edges','pageInfo','totalCount','assignees','dueAt','done','createEvent','manageStages','saveAsTemplate',
  'respond','comment','react','vote','move','moveTask','publish','share','manageColumns','readAllResponses',
  'moderateResponses','rename','edit','sign','use','createMessage','deleteAny','categories','posts','selection',
  'mode','statusFilter','account.canAcceptTransfer','account.canCreate','account.canCreate.allowed',
  'account.canCreate.byEntitlement','account.canCreate.byEntitlement.allowed',
  'account.canCreate.byEntitlement.name','account.canCreate.byEntitlement.reason',
  'account.canCreate.byEntitlement.remaining','account.canCreate.kind','account.canCreate.reason',
  'account.entitlements','account.entitlements.limit','account.entitlements.name','account.entitlements.usage',
  'account.externalSubscriptionLinked','account.host','account.hosted','account.hosted.agents',
  'account.hosted.homepages','account.hosted.packs','account.hosted.spaces','account.id','account.planAssignments',
  'account.planAssignments.assignedAt','account.planAssignments.expiresAt','account.planAssignments.externalRef',
  'account.planAssignments.id','account.planAssignments.plan','account.planAssignments.plan.autoAssignTo',
  'account.planAssignments.plan.enabled','account.planAssignments.plan.entitlements',
  'account.planAssignments.plan.entitlements.limit','account.planAssignments.plan.entitlements.name',
  'account.planAssignments.plan.entitlements.usage','account.planAssignments.plan.id',
  'account.planAssignments.plan.name','account.planAssignments.plan.pricing',
  'account.planAssignments.plan.requiresContact','account.planAssignments.plan.scope',
  'account.planAssignments.plan.sortOrder','account.planAssignments.plan.tier','account.storage',
  'account.storage.allowedMimeTypes','account.storage.can','account.storage.maxFileSize',
  'account.storage.quotaBytes','account.storage.can.upload','account.storage.usedBytes',
  'additionalTechnicalDetails','aiEngine','allDay','allowedMimeTypes','answers','apiKeys.createdAt',
  'apiKeys.expiresAt','apiKeys.id','apiKeys.lastUsedAt','apiKeys.lastUsedFromIp','apiKeys.name','apiKeys.revokedAt',
  'apiKeys.scopes','apiKeys.status','areAnswersRestrictedToBodyOfKnowledge','aspectRatio','assignedAt',
  'attestation','attestations.claims','attestations.expiresAt','attestations.format','attestations.id',
  'attestations.issuedAt','attestations.issuer','attestations.issuerExternal','attestations.kind',
  'attestations.parent','attestations.payloadFile','attestations.payloadFile.createdAt',
  'attestations.payloadFile.id','attestations.payloadFile.mime','attestations.payloadFile.name',
  'attestations.payloadFile.folder','attestations.payloadFile.size','attestations.payloadFile.uploadedBy',
  'attestations.payloadFile.url','attestations.status','attestations.subject','attestations.subjectHash',
  'attestations.verification','attestations.verifiedAt','autoAssignTo','avatar.aspectRatio','avatar.displayName',
  'avatar.file','avatar.file.createdAt','avatar.file.name','avatar.file.folder','avatar.file.uploadedBy',
  'avatar.owner','avatar.sortOrder','banner.aspectRatio','banner.displayName','banner.file',
  'banner.file.createdAt','banner.file.mime','banner.file.name','banner.file.folder','banner.file.size',
  'banner.file.uploadedBy','banner.owner','banner.sortOrder','byEntitlement','calendarLinks',
  'calendarLinks.provider','calendarLinks.url','canAcceptTransfer','canAccessWebWhenAnswering',
  'capabilities.description','capabilities.displayName','capabilities.kind','capabilities.name','card.alt',
  'card.aspectRatio','card.displayName','card.file','card.file.createdAt','card.file.id','card.file.mime',
  'card.file.name','card.file.folder','card.file.size','card.file.uploadedBy','card.file.url','card.owner',
  'card.sortOrder','claims','classifications.id','classifications.label','classifications.selected',
  'classifications.selected.description','classifications.selected.id','classifications.selected.settings',
  'classifications.selected.sortOrder','classifications.selected.value','classifications.settings',
  'classifications.values','classifications.values.description','classifications.values.id',
  'classifications.values.settings','classifications.values.sortOrder','classifications.values.value',
  'columnPolicy.max','columnPolicy.min','columnPolicy.protectedFirst','columns.defaultTemplate',
  'columns.description','columns.id','columns.name','columns.postCount','columns.settings','columns.sortOrder',
  'contentFile.createdAt','contentFile.id','contentFile.mime','contentFile.name','contentFile.folder',
  'contentFile.size','contentFile.uploadedBy','contentFile.url','contributors','count','counts','counts.count',
  'counts.type','createdBy','curated.node','curated.sortOrder','currentStage.defaultTemplate',
  'currentStage.description','currentStage.id','currentStage.name','currentStage.postCount','currentStage.settings',
  'currentStage.sortOrder','deadline','decidedAt','decidedBy','defaultTemplate','direction','document','enabled',
  'endsAt','endsOn','engine.additionalTechnicalDetails','engine.areAnswersRestrictedToBodyOfKnowledge',
  'engine.canAccessWebWhenAnswering','engine.capabilities','engine.displayName','engine.enabled',
  'engine.hostingLocation','engine.isExternal','engine.isInteractionDataUsedForTraining',
  'engine.isUsingOpenWeightsModel','engine.name','entitlements.limit','entitlements.name','entitlements.usage',
  'expiresAt','externalRef','externalSubscriptionLinked','facets.name','facets.namespace','facets.value','flags',
  'format','hasHiddenSpaces','hosted.homepages','hosted.packs','hosted.spaces','hostingLocation','images',
  'images.alt','images.aspectRatio','images.displayName','images.file','images.file.createdAt','images.file.id',
  'images.file.mime','images.file.name','images.file.folder','images.file.size','images.file.uploadedBy',
  'images.file.url','images.owner','images.sortOrder','isExternal','isInteractionDataUsedForTraining',
  'isUsageMonitoredByAlkemio','isUsingOpenWeightsModel','issuedAt','issuer','issuerExternal','joinedAt','label',
  'labels.description','labels.id','labels.settings','labels.sortOrder','labels.value','language','lastUsedAt',
  'lastUsedFromIp','limit','link.description','link.file','link.file.createdAt','link.file.id','link.file.mime',
  'link.file.name','link.file.folder','link.file.size','link.file.uploadedBy','link.file.url','link.id','link.role',
  'link.sortOrder','link.title','link.uri','links.file','links.file.createdAt','links.file.id','links.file.mime',
  'links.file.name','links.file.folder','links.file.size','links.file.uploadedBy','links.file.url','max',
  'maxFileSize','membership.request','membership.request.actor','membership.request.answers',
  'membership.request.availableEvents','membership.request.createdAt','membership.request.createdBy',
  'membership.request.decidedAt','membership.request.decidedBy','membership.request.direction',
  'membership.request.email','membership.request.id','membership.request.language','membership.request.message',
  'membership.request.profileCreated','membership.request.resource','membership.request.roles',
  'membership.request.space','membership.request.state','membership.request.updatedAt',
  'membership.request.withheldRoles','membership.request.withheldRoles.reason',
  'membership.request.withheldRoles.role','membership.request.wouldJoin','membership.request.wouldJoin.displayName',
  'membership.request.wouldJoin.url','membership.roles','membership.status','membership.wouldJoin',
  'membership.wouldJoin.displayName','membership.wouldJoin.url','memberships.joinedAt','memberships.roles',
  'memberships.space','min','mine','modelCard.aiEngine','modelCard.aiEngine.additionalTechnicalDetails',
  'modelCard.aiEngine.areAnswersRestrictedToBodyOfKnowledge','modelCard.aiEngine.canAccessWebWhenAnswering',
  'modelCard.aiEngine.capabilities','modelCard.aiEngine.displayName','modelCard.aiEngine.enabled',
  'modelCard.aiEngine.hostingLocation','modelCard.aiEngine.isExternal',
  'modelCard.aiEngine.isInteractionDataUsedForTraining','modelCard.aiEngine.isUsingOpenWeightsModel',
  'modelCard.aiEngine.name','modelCard.attestation','modelCard.attestation.claims',
  'modelCard.attestation.expiresAt','modelCard.attestation.format','modelCard.attestation.id',
  'modelCard.attestation.issuedAt','modelCard.attestation.issuer','modelCard.attestation.issuerExternal',
  'modelCard.attestation.kind','modelCard.attestation.parent','modelCard.attestation.payloadFile',
  'modelCard.attestation.payloadFile.createdAt','modelCard.attestation.payloadFile.id',
  'modelCard.attestation.payloadFile.mime','modelCard.attestation.payloadFile.name',
  'modelCard.attestation.payloadFile.folder','modelCard.attestation.payloadFile.size',
  'modelCard.attestation.payloadFile.uploadedBy','modelCard.attestation.payloadFile.url',
  'modelCard.attestation.status','modelCard.attestation.subject','modelCard.attestation.subjectHash',
  'modelCard.attestation.verification','modelCard.attestation.verifiedAt','modelCard.monitoring',
  'modelCard.monitoring.isUsageMonitoredByAlkemio','modelCard.spaceUsage','modelCard.spaceUsage.flags',
  'modelCard.spaceUsage.flags.enabled','modelCard.spaceUsage.flags.name','modelCard.spaceUsage.modelCardEntry',
  'modelCardEntry','monitoring','myResponseCount','myVotes','options','options.id','options.mine',
  'options.percentage','options.sortOrder','options.value','options.voters','options.votes','organization',
  'organizations.organization','organizations.roles','owner','payloadFile','pendingInvitations.actor',
  'pendingInvitations.answers','pendingInvitations.availableEvents','pendingInvitations.createdAt',
  'pendingInvitations.createdBy','pendingInvitations.decidedAt','pendingInvitations.decidedBy',
  'pendingInvitations.direction','pendingInvitations.email','pendingInvitations.id','pendingInvitations.language',
  'pendingInvitations.message','pendingInvitations.profileCreated','pendingInvitations.resource',
  'pendingInvitations.roles','pendingInvitations.space','pendingInvitations.state','pendingInvitations.updatedAt',
  'pendingInvitations.withheldRoles','pendingInvitations.withheldRoles.reason',
  'pendingInvitations.withheldRoles.role','pendingInvitations.wouldJoin','pendingInvitations.wouldJoin.displayName',
  'pendingInvitations.wouldJoin.url','percentage','plan','planAssignments.assignedAt','planAssignments.expiresAt',
  'planAssignments.externalRef','planAssignments.id','planAssignments.plan','planAssignments.plan.autoAssignTo',
  'planAssignments.plan.enabled','planAssignments.plan.entitlements','planAssignments.plan.entitlements.limit',
  'planAssignments.plan.entitlements.name','planAssignments.plan.entitlements.usage','planAssignments.plan.id',
  'planAssignments.plan.name','planAssignments.plan.pricing','planAssignments.plan.requiresContact',
  'planAssignments.plan.scope','planAssignments.plan.sortOrder','planAssignments.plan.tier','postCount',
  'preview.createdAt','preview.id','preview.mime','preview.name','preview.folder','preview.size',
  'preview.uploadedBy','preview.url','pricing','profileCreated','protectedFirst','publishedBy','question',
  'questions','quotaBytes','reactions.allowed','reactions.emojis','reactions.myReactionEmoji','reactions.reactors',
  'reactions.reactors.actor','reactions.reactors.at','reactions.reactors.emoji','reactions.total','reason','folder',
  'remaining','request','requiresContact','resource','revokedAt','roles','rollUp','scopes','selected',
  'selection.mode','selection.statusFilter','spaceUsage','stage.defaultTemplate','stage.description','stage.id',
  'stage.name','stage.postCount','stage.settings','stage.sortOrder','stagePolicy.max','stagePolicy.min',
  'stagePolicy.protectedFirst','stages.defaultTemplate','stages.description','stages.id','stages.name',
  'stages.postCount','stages.settings','stages.sortOrder','startsAt','startsOn','storage.allowedMimeTypes',
  'storage.can','storage.maxFileSize','storage.quotaBytes','storage.can.upload','storage.usedBytes','subject',
  'subjectHash','tier','timezone','totalVotes','type','uploadedBy','usage','usedBytes','values','verifiedAt',
  'versions.alt','versions.aspectRatio','versions.displayName','versions.file','versions.file.createdAt',
  'versions.file.id','versions.file.mime','versions.file.name','versions.file.folder','versions.file.size',
  'versions.file.uploadedBy','versions.file.url','versions.owner','versions.sortOrder','voters',
  'votes','withheldRoles','wouldJoin',
  'actors',
  'promote',
  'core.link_role.bsky',
  'core.link_role.cta',
  'core.link_role.github',
  'core.link_role.guidelines',
  'core.link_role.item',
  'core.link_role.linkedin',
  'core.link_role.reference',
  'core.link_role.website',
  'core.classification',
  'lastActivityAt'
);
CREATE TYPE public.authz_read_field_privilege AS (
 field public.authz_read_field,
 privilege public.authz_privilege
);


CREATE TYPE public.authz_read_path AS (path public.authz_read_field[]);


CREATE FUNCTION public.authz_read_field_privileges_valid(p_rules public.authz_read_field_privilege[])
RETURNS boolean LANGUAGE sql IMMUTABLE
SET search_path=pg_catalog,public AS $$
 SELECT p_rules IS NULL OR (
  (cardinality(p_rules)=0 OR array_ndims(p_rules)=1)
  AND NOT EXISTS(SELECT FROM unnest(p_rules) r WHERE r.field IS NULL OR r.privilege IS NULL)
  AND cardinality(p_rules)=(SELECT count(DISTINCT r.field) FROM unnest(p_rules) r)
 )
$$;
-- Same compiled field vocabulary as public.authz_read_field.
CREATE TYPE public.authz_read_reference_control AS ENUM ('no_requirement','privilege');
CREATE TYPE public.authz_read_reference_rule AS (
 field public.authz_read_field,
 control public.authz_read_reference_control,
 privilege public.authz_privilege
);


CREATE FUNCTION public.authz_field_reference_declarations_valid(
 p_platform_fields public.authz_read_field[],p_rules public.authz_read_reference_rule[])
RETURNS boolean LANGUAGE sql IMMUTABLE SET search_path=pg_catalog,public AS $$
 SELECT (p_platform_fields IS NULL OR (
  (cardinality(p_platform_fields)=0 OR array_ndims(p_platform_fields)=1)
  AND NOT EXISTS(SELECT FROM unnest(p_platform_fields) f WHERE f IS NULL)
  AND cardinality(p_platform_fields)=(SELECT count(DISTINCT f) FROM unnest(p_platform_fields) f)
 )) AND (p_rules IS NULL OR (
  (cardinality(p_rules)=0 OR array_ndims(p_rules)=1)
  AND NOT EXISTS(SELECT FROM unnest(p_rules) r WHERE r.field IS NULL OR r.control IS NULL
    OR (r.control='privilege') IS DISTINCT FROM (r.privilege IS NOT NULL))
  AND cardinality(p_rules)=(SELECT count(DISTINCT r.field) FROM unnest(p_rules) r)
 ))
$$;

-- authz_kind_binding, authz_kind_source and authz_kind_binding_valid are dropped; the kind source is the
-- specialization table.
-- Requested data only. Neither this carrier nor its identities attest authority.
CREATE TYPE public.authz_copy_mode AS ENUM ('create','copy');
CREATE TYPE public.authz_copy_node_mode AS ENUM ('new','adopt');

CREATE TYPE public.authz_copy_plan_node AS (
  key text,
  id uuid,
  mode public.authz_copy_node_mode,
  entity_type public.authz_entity_type,
  kind public.authz_entity_kind,
  parent uuid,
  bucket uuid
);
CREATE TYPE public.authz_copy_plan_choice_set AS (
  key text,
  id uuid,
  owner uuid,
  attribute_type uuid
);
CREATE TYPE public.authz_copy_plan_choice AS (
  key text,
  id uuid,
  choice_set uuid
);
CREATE TYPE public.authz_copy_plan_label AS (
  position integer,
  owner uuid,
  choice_set uuid,
  value uuid
);
CREATE TYPE public.authz_copy_plan_file AS (
  bucket uuid,
  digest bytea,
  source_file uuid,
  file_id uuid
);
CREATE TYPE public.authz_copy_plan AS (
  parent uuid,
  account uuid,
  mode public.authz_copy_mode,
  operation public.authz_privilege,
  operation_resource uuid,
  requester uuid,
  effective uuid,
  blueprint jsonb,
  nodes public.authz_copy_plan_node[],
  choice_sets public.authz_copy_plan_choice_set[],
  choices public.authz_copy_plan_choice[],
  labels public.authz_copy_plan_label[],
  files public.authz_copy_plan_file[]
);


CREATE TYPE public.authz_lifecycle_machine AS ENUM (
  'agent','ai_invocation','attestation','identity_binding',
  'membership_request:application','membership_request:invitation','membership_request:offer','membership_request:platform_invitation','notification_delivery',
  'organization:status','organization:verification','parked_actor','post',
  'space','user'
);

CREATE TYPE public.authz_lifecycle_binding AS (
  state_column text,entity_kind public.authz_entity_kind,machine_kind public.authz_lifecycle_machine,operation_handler text
);

CREATE TYPE public.authz_lifecycle_effect AS (handler text,completion_event text);

CREATE FUNCTION public.membership_request_progress_valid(
  p_kind public.authz_entity_kind,p_state text,p_profile_created boolean)
RETURNS boolean LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
  SELECT COALESCE(CASE p_kind
    WHEN 'membership_application' THEN p_state IS NOT NULL AND p_profile_created IS NULL
    WHEN 'membership_invitation' THEN p_state IS NOT NULL AND p_profile_created IS NULL
    WHEN 'membership_offer' THEN p_state IS NOT NULL AND p_profile_created IS NULL
    WHEN 'platform_invitation' THEN p_state IS NOT NULL AND p_profile_created IS NOT DISTINCT FROM (p_state='archived')
    ELSE false END,false)
$$;

-- The shape check no longer reads the dropped kind binding.
CREATE FUNCTION public.authz_lifecycle_bindings_valid(p_bindings public.authz_lifecycle_binding[])
RETURNS boolean LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
 SELECT CASE WHEN p_bindings IS NULL THEN true
 ELSE COALESCE((cardinality(p_bindings)=0 OR array_ndims(p_bindings)=1)
   AND NOT EXISTS(SELECT FROM unnest(p_bindings) b WHERE b.entity_kind IS NULL
     OR b.state_column IS NULL OR btrim(b.state_column)=''
     OR NOT ((b.machine_kind IS NULL AND b.operation_handler IS NULL)
       OR (b.machine_kind IS NOT NULL
         AND (b.operation_handler IS NULL OR btrim(b.operation_handler)<>''))))
   AND NOT EXISTS(SELECT FROM unnest(p_bindings) b GROUP BY b.state_column,b.entity_kind HAVING count(*)>1),false) END
$$;

CREATE TYPE actor_listing AS ENUM ('search','directory','members','mentions');

-- Typed private-read declarations; no JSON hot-path grammar.
-- Labels = db/seed/types/vocab-authz_read_context.tsv.
CREATE TYPE public.authz_read_context AS ENUM (
  'Node','Actor','User','Organization','Agent','GenericActor','Space','Post','Document','Template','Room',
  'Conversation','Forum','ForumCategory','InnovationPack','InnovationHub','KnowledgeBase'
);
-- Labels = db/seed/types/vocab-authz_read_action.tsv.
CREATE TYPE public.authz_read_action AS ENUM (
  'read','update','delete','archive','createPost','createSubspace','createDocument','invite','manageMembers',
  'manageTemplates','upload','readActivity','join','apply','message','readPII','createEvent','manageStages',
  'saveAsTemplate','respond','comment','react','vote','move','moveTask','publish','share','manageColumns',
  'readAllResponses','moderateResponses','rename','edit','sign','use','createMessage','deleteAny',
  'editPlatformSettings'
);
-- Labels = db/seed/types/vocab-authz_read_resource.tsv.
CREATE TYPE public.authz_read_resource AS ENUM (
  'self','source','root','destination','platform','comments','space','responses'
);
CREATE TYPE public.authz_read_handle_policy AS ENUM ('minted','none');
CREATE TYPE public.authz_read_guard AS (owner uuid,field public.authz_read_field);
CREATE TYPE public.authz_read_field_path AS (
 field public.authz_read_field,path public.authz_read_field[]
);
CREATE TYPE public.authz_read_presentation AS (
 boot_supported boolean,handle_policy public.authz_read_handle_policy,fixed_face boolean,
 face_sources public.authz_entity_type[],face_names text[]
);
CREATE TYPE public.authz_projection_variant AS (
 value public.authz_entity_type,types public.authz_read_context[]
);
CREATE TYPE public.authz_projection_context AS (
 name public.authz_read_context,types public.authz_read_context[],variants public.authz_projection_variant[]
);
CREATE TYPE public.authz_projection_origin AS (
 origin_path public.authz_read_field[],context public.authz_read_context
);
CREATE TYPE public.authz_projection_reference AS (
 origin_path public.authz_read_field[],field_path public.authz_read_field[],field public.authz_read_field,
 context public.authz_read_context,from_root boolean
);
CREATE TYPE public.authz_projection_resource AS (
 name public.authz_read_resource,owner boolean,id uuid,field_path public.authz_read_field[],
 furthest_ancestor_type public.authz_entity_type
);
CREATE TYPE public.authz_projection_order AS (
 binding public.authz_read_order_binding,fields public.authz_read_path[],require_root_disclosure boolean,
 boolean_ascending boolean,number_ascending boolean,text_ascending boolean,time_ascending boolean,id_ascending boolean
);
CREATE DOMAIN public.attribute_kind AS text CHECK (VALUE IN ('section','setting','choice_set','actor_state','attestation','notification','outbox','message','link_role'));
CREATE TYPE public.authz_projection_attribute AS (
 attribute_type_id uuid,field_path public.authz_read_field[],output_path text[],expected_kind public.attribute_kind
);
CREATE TYPE public.authz_read_projection AS (
 contexts public.authz_projection_context[],namespaces public.authz_read_path[],
 root_origins public.authz_projection_origin[],reference_bindings public.authz_projection_reference[],
 can_path public.authz_read_field[],resources public.authz_projection_resource[],orders public.authz_projection_order[],
 presentation public.authz_read_presentation,fields public.authz_read_field_path[],
 required_fields public.authz_read_path[],
 entity_attribute_bindings public.authz_projection_attribute[],
 label_bindings public.authz_projection_attribute[],
 stored_settings_binding public.authz_projection_attribute
);
CREATE TYPE public.authz_read_can_operand AS (resource public.authz_read_resource,privilege public.authz_privilege);
CREATE TYPE public.authz_read_can_rule AS (
 kind public.authz_entity_kind,name public.authz_read_action,any_of public.authz_privilege[],
 all_of public.authz_read_can_operand[],contexts public.authz_read_context[]
);

CREATE TABLE entity_type_config (
  lifecycle_bindings public.authz_lifecycle_binding[],
  CONSTRAINT lifecycle_binding_shape CHECK (public.authz_lifecycle_bindings_valid(lifecycle_bindings)),
  entity_type          public.authz_entity_type PRIMARY KEY,
  is_actor             boolean NOT NULL DEFAULT false,
  allowed_in_template  boolean NOT NULL DEFAULT false, -- authoring bodies exclude operational entities; explicit opt-in
  requires_profile     boolean NOT NULL DEFAULT false,
  specialization_table text,                       -- NULL = spine row only
  max_children         integer,                    -- NULL = unlimited
  principal_capable    boolean NOT NULL DEFAULT false, -- may hold direct/peer privileges; agent audience eligibility is separately declared by kind
  lifecycle_kind       public.authz_lifecycle_machine,                       -- lifecycle_state / lifecycle_transition kind of that column
  options              jsonb NOT NULL DEFAULT '{}', -- type-level defaults (merged under instance settings at write time)
  api_key_live_cap      integer NOT NULL DEFAULT 0 CHECK (api_key_live_cap>=0), -- zero refuses minting
  authz_audiences public.authz_audience[],
  authz_principal_roles public.authz_relation[] NOT NULL,
  credential_wildcard boolean NOT NULL,
  membership_entry_role public.authz_relation,
  membership_invitee_role public.authz_credential_role,
  revoke_dependents_roles public.authz_credential_role[] NOT NULL,
  authz_kind_audiences public.authz_kind_audience[] NOT NULL,
  -- The evaluator reads a type's kind and actor status from these declared
  -- columns (none named in its code), and the one public annotation (the anonymous actor's READ) from its type.
  authz_kind_column text,
  authz_status_column text,
  authz_public_annotation public.authz_privilege CHECK (authz_public_annotation IS NULL OR is_actor),
  CONSTRAINT authz_subject_json_retired CHECK (
    NOT options ?| ARRAY['audiences','principal_roles','credential_wildcard','membership_entry_role','membership_invitee_role']
    AND NOT jsonb_path_exists(options,'$.agent_kinds.*.audiences')
    AND NOT jsonb_path_exists(options,'$.role_rules.*.revoke_dependents')),
  CONSTRAINT authz_subject_arrays CHECK (
    (cardinality(authz_audiences)=0 OR authz_audiences IS NULL OR array_ndims(authz_audiences)=1)
    AND array_position(authz_audiences,NULL) IS NULL
    AND (cardinality(authz_principal_roles)=0 OR array_ndims(authz_principal_roles)=1)
    AND array_position(authz_principal_roles,NULL) IS NULL
    AND (cardinality(revoke_dependents_roles)=0 OR array_ndims(revoke_dependents_roles)=1)
    AND array_position(revoke_dependents_roles,NULL) IS NULL
    AND (cardinality(authz_kind_audiences)=0 OR array_ndims(authz_kind_audiences)=1)),
  privilege_ceiling public.authz_privilege[],
  CONSTRAINT authz_ceiling_typed CHECK (
  NOT options ? 'privilege_ceiling' AND (privilege_ceiling IS NULL OR (
    (cardinality(privilege_ceiling)=0 OR array_ndims(privilege_ceiling)=1)
    AND array_position(privilege_ceiling,NULL) IS NULL))
),
  CONSTRAINT credential_member_limit_json_retired CHECK (NOT options ? 'max_members'),
  direct_grant_existing_role public.authz_credential_role,
  creation_rules public.authz_creation_rule[] NOT NULL,
  CONSTRAINT creation_rules_shape CHECK (public.authz_creation_rules_valid(creation_rules)),
  CONSTRAINT creation_privilege_json_retired
  CHECK (NOT options ? 'creation_privilege'),
  admin_list_privilege public.authz_privilege,
  -- innovation_pack and innovation_hub carry an admin list and are not actors.
  CONSTRAINT admin_list_privilege_not_json CHECK (NOT options ? 'admin_list_privilege'),
  file_staging_grace_seconds integer,
  CONSTRAINT platform_file_staging_grace_positive CHECK (
    entity_type<>'platform' OR
    (file_staging_grace_seconds IS NOT NULL AND file_staging_grace_seconds>0)
  ),
  CONSTRAINT file_staging_grace_not_json CHECK (
    NOT options ? 'file_staging_grace_seconds'
  ),
  read_projection public.authz_read_projection,
  CONSTRAINT read_presentation_consistent CHECK (
  read_projection IS NOT DISTINCT FROM NULL::public.authz_read_projection OR (
   ((read_projection).presentation).boot_supported IS NOT NULL
   AND ((read_projection).presentation).handle_policy IS NOT NULL
   AND ((read_projection).presentation).fixed_face IS NOT NULL
   AND ((read_projection).presentation).boot_supported=
    COALESCE(options->'boot_node'='true'::jsonb,false)
   AND ((read_projection).presentation).handle_policy::text IS NOT DISTINCT FROM options->>'handle'
   AND ((read_projection).presentation).fixed_face=(options ? 'face')
   AND ((read_projection).presentation).face_sources IS NOT NULL
   AND ((read_projection).presentation).face_names IS NOT NULL
   AND cardinality(((read_projection).presentation).face_sources)=
    cardinality(((read_projection).presentation).face_names)
   AND array_position(((read_projection).presentation).face_sources,NULL) IS NULL
   AND array_position(((read_projection).presentation).face_names,NULL) IS NULL
   AND CASE WHEN ((read_projection).presentation).fixed_face THEN
    jsonb_object(((read_projection).presentation).face_sources::text[],
     ((read_projection).presentation).face_names)=options->'face'
    AND cardinality(((read_projection).presentation).face_sources)=
     jsonb_array_length(jsonb_path_query_array(options->'face','$.keyvalue()'))
   ELSE cardinality(((read_projection).presentation).face_sources)=0 END
  ) IS TRUE
 ),
  read_can_rules public.authz_read_can_rule[],
  CONSTRAINT typed_read_projection_only CHECK (NOT options ? 'read_projection'),
  CONSTRAINT typed_read_can_only CHECK (NOT options ? 'can_rules'),
  read_field_privileges public.authz_read_field_privilege[],
  read_meta_fields public.authz_read_field[],
  CONSTRAINT read_field_privileges_shape CHECK (
  public.authz_read_field_privileges_valid(read_field_privileges)),
  CONSTRAINT read_meta_fields_shape CHECK (read_meta_fields IS NULL OR (
  (cardinality(read_meta_fields)=0 OR array_ndims(read_meta_fields)=1)
  AND array_position(read_meta_fields,NULL) IS NULL)),
  CONSTRAINT field_disclosure_not_json CHECK (
  NOT options ? 'read_field_privileges' AND NOT options ? 'read_meta_fields'),
  platform_read_fields public.authz_read_field[],
  read_reference_privileges public.authz_read_reference_rule[],
  CONSTRAINT field_reference_declarations_shape CHECK (
  public.authz_field_reference_declarations_valid(platform_read_fields,read_reference_privileges)),
  CONSTRAINT field_reference_not_json CHECK (
  NOT options ? 'read_field_scopes' AND NOT options ? 'read_reference_privileges'),
  -- Issued served-domain metadata; absence is unsupported, never implicit deny.
  authz_served_kinds public.authz_entity_kind[],
  authz_served_privileges public.authz_privilege[],
  authz_served_condition bigint,
  -- No requires_parent, status_column or authz_kind_binding; the kind source is the specialization table.
  CONSTRAINT link_roles_not_json CHECK (NOT options ? 'link_roles'),
  default_allowed_mime text[] NOT NULL,
  CONSTRAINT default_allowed_mime_shape CHECK (
    CASE WHEN cardinality(default_allowed_mime)>0 AND array_ndims(default_allowed_mime)<>1
      THEN false ELSE array_position(default_allowed_mime,NULL) IS NULL END),
  CONSTRAINT default_allowed_mime_json_retired CHECK (NOT options ? 'default_allowed_mime'),
  listing_exclusions actor_listing[] NOT NULL DEFAULT '{}',
  service_profile_listing_exclusions actor_listing[] NOT NULL DEFAULT '{}'
);
-- One entity type carries the public annotation.
CREATE UNIQUE INDEX authz_public_annotation_type ON public.entity_type_config ((true))
  WHERE authz_public_annotation IS NOT NULL;
-- Account creation reads only types that declare an entitlement map.
CREATE INDEX idx_entity_type_creation_entitlement ON entity_type_config((options ? 'entitlement'),entity_type);

-- allowed parent → child edges; max_depth bounds nesting of child_type under itself
CREATE TABLE entity_type_allowed_hierarchy (
  parent_type public.authz_entity_type NOT NULL REFERENCES entity_type_config(entity_type),
  child_type  public.authz_entity_type NOT NULL REFERENCES entity_type_config(entity_type),
  max_depth   integer,                             -- consecutive same-type ancestors allowed; NULL = unlimited; space→space is 2
  PRIMARY KEY (parent_type, child_type)
);

-- The tree has no NULL root; the platform is its own parent.
-- updated_at on every entity, written by the changing query. Required creator.
-- authz_settings is gone; rule-read facts live in entity_fact.
CREATE TABLE entity (
  id            uuid PRIMARY KEY DEFAULT uuidv7(),
  entity_type   public.authz_entity_type NOT NULL REFERENCES entity_type_config(entity_type),
  parent_id     uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE,
  handle        text,                              -- URL segment
  authoring_scope_id uuid,                         -- cache of position: template self or inherited parent scope; trigger-owned, NULL live
  created_by    uuid NOT NULL REFERENCES entity(id),
  created_at    timestamptz NOT NULL DEFAULT now(),
  updated_at    timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT entity_platform_self_parent CHECK ((parent_id = id) = (entity_type = 'platform')),
  UNIQUE (id, entity_type),
  CONSTRAINT membership_request_handle_absent CHECK (entity_type <> 'membership_request' OR handle IS NULL),
  CONSTRAINT entity_handle_grammar CHECK(handle IS NULL OR (length(handle) BETWEEN 1 AND 64 AND handle ~ '^[a-z0-9](-?[a-z0-9])*$'))
);
CREATE INDEX idx_entity_parent ON entity(parent_id,id);
CREATE INDEX idx_entity_type_parent ON entity(entity_type,parent_id,id);
-- Mention keyset: skip kinds outside the deployment list without fetching their heap rows.
CREATE INDEX idx_entity_mention_keyset ON entity(created_at,id) INCLUDE (entity_type);
CREATE UNIQUE INDEX uq_entity_platform ON entity((true)) INCLUDE(id) WHERE parent_id=id;
-- The one forum (db/seed/types/entity_type_allowed_hierarchy.tsv platform->forum) was the space kind forum that
-- space hosting kept single; as its own entity type it stays single here.
CREATE UNIQUE INDEX uq_entity_forum ON entity(entity_type) WHERE entity_type = 'forum';
CREATE UNIQUE INDEX uq_one_account_per_owner ON entity(parent_id) WHERE entity_type = 'account';
-- Existing type and actual parent; VC additionally retains its global key.
CREATE UNIQUE INDEX uq_entity_handle ON entity(entity_type,parent_id,handle) WHERE handle IS NOT NULL;
CREATE UNIQUE INDEX uq_entity_vc_handle ON entity(handle) WHERE entity_type='virtual_contributor' AND handle IS NOT NULL;
-- Pack and hub handles are unique platform-wide per type.
CREATE UNIQUE INDEX uq_entity_pack_hub_handle ON entity(entity_type,handle)
  WHERE entity_type IN ('innovation_pack','innovation_hub') AND handle IS NOT NULL;

CREATE TABLE agent_config_secret_path (
  kind public.authz_agent_kind NOT NULL,
  input_path text NOT NULL,
  reference_path text NOT NULL,
  PRIMARY KEY (kind,input_path)
);


CREATE TABLE platform_actor_seed (
  handle text PRIMARY KEY,
  entity_type public.authz_entity_type NOT NULL REFERENCES entity_type_config(entity_type),
  source_type public.authz_entity_type NOT NULL REFERENCES entity_type_config(entity_type)
);

CREATE TABLE entity_marker (
  name text PRIMARY KEY,
  entity_id uuid NOT NULL REFERENCES entity(id) ON DELETE RESTRICT
);

CREATE TABLE entity_list_order (
  kind public.authz_entity_type PRIMARY KEY, -- keyed by entity type
  column_name name NOT NULL,
  descending boolean NOT NULL
);

CREATE TABLE delete_blocker_kind (
  kind text PRIMARY KEY,
  meaning text NOT NULL,
  resource_kinds public.authz_entity_type[] NOT NULL -- entity types
);

CREATE TABLE retention_policy (
  family text PRIMARY KEY,
  relation regclass NOT NULL,
  clock_column name NOT NULL,
  action text NOT NULL CHECK (action IN ('delete','expire'))
);

-- THE registry: every declared attribute, choice set, section, setting, post kind option
CREATE TYPE public.link_role_key AS ENUM ('reference','mxc','mxc_avatar');

CREATE TYPE public.link_role_behavior AS (
 authorizes_file boolean,
 portable boolean,
 user_writable boolean,
 user_visible boolean
);

CREATE TABLE attribute_type (
  id                   uuid PRIMARY KEY DEFAULT uuidv7(),
  namespace            text NOT NULL,              -- 'core', 'matrix', 'whiteboard', plugin namespaces
  name                 text NOT NULL,
  kind                 public.attribute_kind NOT NULL,
  UNIQUE (kind, id),
  link_role_key        public.link_role_key,
  link_behavior        public.link_role_behavior,
  description          text,
  allowed_entity_types public.authz_entity_type[] NOT NULL DEFAULT '{}'::public.authz_entity_type[], -- empty = any
  value_schema         jsonb,
  governs              text NOT NULL DEFAULT 'value' CHECK (governs IN ('options','value','payload')),
  read_privilege       public.authz_privilege,
  CONSTRAINT typed_attribute_read_only CHECK (options#>'{privileges,read}' IS NULL),
  options              jsonb NOT NULL DEFAULT '{}', -- {privileges:{write}, realtime:{scope}, clone:bool, indexed:bool,
                                                    --  cardinality:{min,max}, per_actor:bool, aggregate:'count'|'sum', ordered:bool, mode:'open'|'closed',
                                                    --  handler:'<Go AttributeHandler name>' (Validate/Derive/Project) — NULL = generic behaviour only}
  CONSTRAINT ck_attribute_parking_policy CHECK (
    NOT options ? 'parking' OR COALESCE(
      jsonb_typeof(options->'parking')='object'
      AND jsonb_typeof(options#>'{parking,retain}')='boolean'
      AND jsonb_typeof(options#>'{parking,patch}')='object'
      AND (options->'parking')-ARRAY['retain','patch']='{}'::jsonb,false)),
  CONSTRAINT ck_attribute_lifecycle_policy CHECK (
    NOT options ? 'lifecycle' OR COALESCE(kind='actor_state'
      AND jsonb_typeof(options->'lifecycle')='object'
      AND (options->'lifecycle')-ARRAY['immutable','transitions','deletable']='{}'::jsonb
      AND jsonb_typeof(options#>'{lifecycle,immutable}')='array'
      AND NOT jsonb_path_exists(options,'strict $.lifecycle.immutable[*] ? (@.type() != "string")','{}',true)
      AND jsonb_typeof(options#>'{lifecycle,transitions}')='object'
      AND options#>'{lifecycle,transitions}'<>'{}'::jsonb
      AND NOT jsonb_path_exists(options,'strict $.lifecycle.transitions.* ? (@.type() != "array")','{}',true)
      AND NOT jsonb_path_exists(options,'strict $.lifecycle.transitions.*[*] ? (@.type() != "string")','{}',true)
      AND jsonb_typeof(options#>'{lifecycle,deletable}')='boolean',false)),
  CONSTRAINT link_role_declaration_shape CHECK (
    CASE WHEN kind='link_role' THEN namespace='core.link_role'
      AND (link_behavior).authorizes_file IS NOT NULL
      AND (link_behavior).portable IS NOT NULL
      AND (link_behavior).user_writable IS NOT NULL
      AND (link_behavior).user_visible IS NOT NULL
    ELSE link_role_key IS NULL AND link_behavior IS NOT DISTINCT FROM NULL::public.link_role_behavior END),
  UNIQUE (namespace, name),
  UNIQUE (id,kind),
  UNIQUE (link_role_key),
  -- The fact definition has no binding and no default (fact_type.default_value per entity type),
  -- nor a kind; fact_type.value_kind is the one carrier, from the fact-name vocabulary.
  authz_fact_name public.authz_fact_name,
  authz_fact_domain public.authz_scalar[],
  CONSTRAINT attribute_type_authz_owner_shape
  CHECK (CASE WHEN cardinality(allowed_entity_types)=0 THEN true
    WHEN array_ndims(allowed_entity_types)=1 THEN array_position(allowed_entity_types,NULL) IS NULL
    ELSE false END),
  CONSTRAINT attribute_type_authz_fact_shape
  CHECK (CASE WHEN authz_fact_name IS NULL THEN authz_fact_domain IS NULL
    ELSE authz_fact_domain IS NULL OR public.authz_predicate_values_valid(authz_fact_domain) END),
  actor_only boolean NOT NULL DEFAULT false,
  -- A declaration whose rows mask acting-for.
  authz_masks_acting boolean NOT NULL DEFAULT false CHECK (NOT authz_masks_acting OR actor_only),
  allowed_post_kinds public.authz_entity_kind[],
  CONSTRAINT attribute_post_kinds_shape CHECK (allowed_post_kinds IS NULL OR (
    (cardinality(allowed_post_kinds)=0 OR array_ndims(allowed_post_kinds)=1)
    AND array_position(allowed_post_kinds,NULL) IS NULL)),
  CONSTRAINT attribute_placement_json_retired
  CHECK (NOT options ?| ARRAY['actor_only','allowed_post_kinds'])
);

-- IdentityCaptureFact needs an exact dotted event key. ActivityOutboxSpec also uses it.
CREATE INDEX idx_attribute_type_outbox_key ON attribute_type ((namespace||'.'||name)) WHERE kind='outbox';

-- Route and public config lookups use the same event declarations by their selected keys.
ALTER TABLE public.attribute_type
 ADD COLUMN activity_producer_intent text GENERATED ALWAYS AS
  (CASE WHEN kind='outbox' THEN options#>>'{producer,route,intent}' END) STORED,
 ADD COLUMN public_event_kind text GENERATED ALWAYS AS
  (CASE WHEN kind='notification' THEN kind::text WHEN kind='outbox'
   AND options#>>'{activity,legacy_kind}' IS NOT NULL
   AND (options->'bindings' ? 'activity' OR options->'pending_capabilities' ? 'activity') THEN kind::text END) STORED;
CREATE INDEX idx_attribute_type_activity_intent ON public.attribute_type(activity_producer_intent) WHERE activity_producer_intent IS NOT NULL;
CREATE INDEX idx_attribute_type_public_event_kind ON public.attribute_type(public_event_kind) WHERE public_event_kind IS NOT NULL;

CREATE FUNCTION public.link_protocol_role(p_key public.link_role_key) RETURNS uuid
LANGUAGE plpgsql STABLE SET search_path=pg_catalog,public AS $$
DECLARE id_ uuid;
BEGIN
 SELECT id INTO id_ FROM public.attribute_type WHERE kind='link_role' AND link_role_key=p_key;
 IF NOT FOUND THEN RAISE EXCEPTION 'missing protocol link role %',p_key USING ERRCODE='AKF03'; END IF;
 RETURN id_;
END $$;

-- ----------------------------------------------------------------------------
-- 2. ATTRIBUTES, CHOICE SETS, LABELS
-- ----------------------------------------------------------------------------

-- entity-scoped JSON payloads: sections (about/guidelines/form), settings documents
CREATE TABLE entity_attribute (
  entity_id         uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE,
  attribute_type_id uuid NOT NULL REFERENCES attribute_type(id) ON DELETE CASCADE,
  value             jsonb NOT NULL,
  updated_by        uuid NOT NULL REFERENCES entity(id),
  updated_at        timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (entity_id, attribute_type_id)
);

-- The facts each entity type may carry, with that type's default where one exists
-- (none for template-supplied facts and lifecycle_state).
CREATE TABLE fact_type (
  fact_id       public.authz_fact_name NOT NULL,
  entity_type   public.authz_entity_type NOT NULL REFERENCES entity_type_config(entity_type),
  default_value public.authz_scalar CHECK (default_value IS NULL OR public.authz_scalar_valid(default_value)),
  -- The fact's declared value kind, rendered from its one source (rules-vocab
  -- vocab-authz_fact_name.tsv value_kind); the composite key lets entity_fact keep stored values to that kind.
  value_kind    public.authz_value_kind NOT NULL,
  machine       public.authz_lifecycle_machine,
  PRIMARY KEY (fact_id, entity_type),
  UNIQUE (fact_id, entity_type, value_kind),
  -- A type default is a value of the fact's declared kind, as a stored fact is.
  CONSTRAINT fact_type_default_kind CHECK (default_value IS NULL OR (default_value).kind = value_kind)
);

-- The single carrier of every fact a rule reads; one typed
-- value per (entity, fact), admitted only for a declared (fact, entity type) pair and only of the fact's value kind
-- (db/seed/rules-vocab/vocab-authz_fact_name.tsv).
CREATE TABLE entity_fact (
  entity_id   uuid NOT NULL,
  entity_type public.authz_entity_type NOT NULL,
  fact_id     public.authz_fact_name NOT NULL,
  value       public.authz_scalar NOT NULL,
  -- The only declarative way to keep stored values to their declared kind (a CHECK cannot
  -- read rows; no trigger): a database-maintained derived copy that cannot drift, keyed to the fact type's value kind.
  value_kind  public.authz_value_kind GENERATED ALWAYS AS ((value).kind) STORED,
  machine     public.authz_lifecycle_machine,
  state       text GENERATED ALWAYS AS ((value).string_value) STORED,
  CHECK (machine IS NULL OR state IS NOT NULL),
  PRIMARY KEY (entity_id, fact_id),
  FOREIGN KEY (entity_id, entity_type) REFERENCES entity(id, entity_type) ON DELETE CASCADE,
  FOREIGN KEY (fact_id, entity_type, value_kind) REFERENCES fact_type(fact_id, entity_type, value_kind),
  CONSTRAINT entity_fact_value_kind CHECK (public.authz_scalar_valid(value))
);

-- per-actor-per-entity state: reactions, votes, read watermarks, bookmarks, last-seen
CREATE TABLE entity_actor_attribute (
  entity_id         uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE,
  actor_id          uuid NOT NULL REFERENCES entity(id) ON DELETE RESTRICT,
  attribute_type_id uuid NOT NULL REFERENCES attribute_type(id) ON DELETE CASCADE,
  state_key         text NOT NULL DEFAULT '',
  value             jsonb NOT NULL,
  created_at        timestamptz NOT NULL DEFAULT now(),
  updated_at        timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (entity_id, actor_id, attribute_type_id, state_key),
  authz_delegation_mask public.authz_delegation_mask,
  CHECK (authz_delegation_mask IS NOT DISTINCT FROM NULL OR (
    state_key='' AND (authz_delegation_mask).all_privileges IS NOT NULL
    AND (authz_delegation_mask).privileges IS NOT NULL
    AND (cardinality((authz_delegation_mask).privileges)=0 OR array_ndims((authz_delegation_mask).privileges)=1)
    AND array_position((authz_delegation_mask).privileges,NULL) IS NULL
    AND ((authz_delegation_mask).resources IS NULL OR cardinality((authz_delegation_mask).resources)=0
      OR array_ndims((authz_delegation_mask).resources)=1)
    AND array_position((authz_delegation_mask).resources,NULL) IS NULL))
);
CREATE UNIQUE INDEX authz_delegation_pair ON public.entity_actor_attribute (entity_id,actor_id)
  WHERE authz_delegation_mask IS DISTINCT FROM NULL;
CREATE INDEX idx_eaa_actor ON entity_actor_attribute(actor_id, attribute_type_id, updated_at);
-- Sweep explicit connection expiry or stock-device idle time.
CREATE INDEX idx_eaa_kind_expiry_updated ON entity_actor_attribute(attribute_type_id, (value->'expires_at_unix'), updated_at);
-- Sweep browser-session sync records past their resume window after the last write (#410).
CREATE INDEX idx_eaa_kind_updated ON entity_actor_attribute(attribute_type_id, updated_at);

-- a choice set instance: platform-wide (owner NULL) or owned by a space/post
-- core.stage settings defaults: space owner min=1/max=8;
-- post owner (task columns) min=1/max=NULL (no ceiling). Explicit valid instance overrides win.
-- Space defaults preserve legacy innovation.flow.constants.ts:17-20; the flow UI's ceiling
-- does not constrain task boards. An existing stage choice set retains a destination column.
-- Intents serialize count+write per choice set, reject delete at count<=effective min and
-- insert above a finite effective max; AKV01 remains the last-stage-with-posts backstop.
-- protected_first is an integer N>=0 (default 0): leading stages preserved by template
-- apply only, not a user delete/reorder restriction. Legacy
-- innovation.flow.constants.ts:31 and innovation.flow.service.ts:358-373 define this count.
-- choice.settings.protected=true independently guards user deletion.
CREATE TABLE choice_set (
  id                uuid PRIMARY KEY DEFAULT uuidv7(),
  attribute_type_id uuid NOT NULL REFERENCES attribute_type(id) ON DELETE CASCADE,
  owner_entity_id   uuid REFERENCES entity(id) ON DELETE CASCADE,
  name              text NOT NULL DEFAULT 'default', -- multiple instances only without a registry instance_name
  settings          jsonb NOT NULL DEFAULT '{}'    -- instance overrides + kind contract: stage {min,max,protected_first}; poll {question,status open|closed,deadline,min,max,results_visibility,results_detail percentage|count|full,allow_add}; classification {display_label,selection one|many,max}
);
CREATE UNIQUE INDEX uq_choice_set_owner ON choice_set(attribute_type_id, COALESCE(owner_entity_id,'00000000-0000-0000-0000-000000000000'), name);
-- an owner's choice sets: file texts, retirement, the entity delete cascade
CREATE INDEX idx_choice_set_owner_entity ON choice_set(owner_entity_id);
CREATE INDEX idx_choice_set_global_type ON choice_set(attribute_type_id) WHERE owner_entity_id IS NULL;

-- A fixed instance name plus uq_choice_set_owner makes canonical choice sets singletons.
CREATE OR REPLACE FUNCTION trg_choice_set_instance() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT FROM attribute_type t LEFT JOIN entity e ON e.id=NEW.owner_entity_id
    LEFT JOIN post p ON p.id=e.id WHERE t.id=NEW.attribute_type_id
    AND ((t.options->>'instance_name' IS NOT NULL AND (NEW.name<>(t.options->>'instance_name') OR NEW.owner_entity_id IS NULL))
      OR (t.allowed_post_kinds IS NOT NULL AND NOT COALESCE(attribute_applies(t,e.entity_type,p.content_kind),false)))) THEN
    RAISE EXCEPTION 'choice_set requires its declared instance name, owner and post kind' USING ERRCODE='AKV03'; END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER choice_set_instance BEFORE INSERT OR UPDATE OF attribute_type_id,owner_entity_id,name ON choice_set
  FOR EACH ROW EXECUTE FUNCTION trg_choice_set_instance();

CREATE TABLE choice (
  id            uuid PRIMARY KEY DEFAULT uuidv7(),
  choice_set_id uuid NOT NULL REFERENCES choice_set(id) ON DELETE CASCADE,
  value         text NOT NULL,
  description   text,
  sort_order    integer NOT NULL DEFAULT 0,
  settings      jsonb NOT NULL DEFAULT '{}',       -- stage {visible, description_display_mode, show_publish_details, sidebar[], allow_new_posts, protected}; column {colour}
  created_by    uuid REFERENCES entity(id) ON DELETE SET NULL,
  UNIQUE (choice_set_id, value)
);
CREATE INDEX idx_choice_order ON choice(choice_set_id, sort_order);
CREATE INDEX idx_choice_by_set ON choice(choice_set_id);
CREATE INDEX idx_choice_read_by_set ON choice(choice_set_id) WHERE settings->>'kind'='READ';

-- a label: entity ∈ value; actor_id set for per-actor choice sets (votes, reactions)
CREATE TABLE label (
  entity_id  uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE,
  value_id   uuid NOT NULL REFERENCES choice(id) ON DELETE CASCADE,
  actor_id   uuid REFERENCES entity(id) ON DELETE CASCADE,
  sort_order integer NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX uq_label ON label(entity_id, value_id, COALESCE(actor_id,'00000000-0000-0000-0000-000000000000'));
CREATE INDEX idx_label_value ON label(value_id, entity_id);
CREATE INDEX idx_label_entity ON label(entity_id);

-- ----------------------------------------------------------------------------
-- 3. PROFILE, FILES, LINKS
-- ----------------------------------------------------------------------------

CREATE TABLE profile (
  entity_id    uuid PRIMARY KEY,
  display_name text CONSTRAINT ck_profile_display_name_length CHECK (char_length(btrim(display_name)) BETWEEN 1 AND 128),
  tagline      text,
  description  text,                               -- markdown (rich text may become a document later)
  location     jsonb,                              -- {country, city, lat, lng}
  updated_at   timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE storage_bucket (
  entity_id       uuid PRIMARY KEY REFERENCES entity(id) ON DELETE CASCADE,
  allowed_mime    text[] NOT NULL DEFAULT '{}',
  max_file_size   bigint NOT NULL,
  quota_bytes     bigint
);

-- STORAGE ENGINE (cmd/file): blobs are immutable, content-addressed, replicated to configured targets of ANY adapter
-- kind (S3, block/FS, ...); every target is an equal replica with no primary; the local block
-- volume is a non-persistent cache, never a target.
CREATE TABLE storage_target (
  name       text PRIMARY KEY,
  kind       text NOT NULL,                        -- storage adapter name (s3, fs, ... ); unknown adapter fails file-container startup
  endpoint   text NOT NULL,
  bucket     text,
  priority   integer NOT NULL DEFAULT 100,          -- read preference (lower first)
  enabled    boolean NOT NULL DEFAULT true
);
-- publication and replication read the enabled targets in read order
CREATE INDEX idx_storage_target_enabled ON storage_target(priority,name) WHERE enabled;

CREATE TABLE blob (
  content_hash bytea PRIMARY KEY,                   -- SHA-256 of the processed bytes: content identity, verifies bytes
  name         text NOT NULL UNIQUE CHECK (length(name)>0), -- storage identity from its own naming function, never derived from content_hash; every location is aa/bb/<name>, never stored
  size         bigint NOT NULL,
  committed    boolean NOT NULL DEFAULT false,      -- row inserted BEFORE the first put, flipped in the file-row tx; uncommitted + old + unreferenced = orphan object
  created_at   timestamptz NOT NULL DEFAULT now()
);


-- replication ledger: a pending row per enabled target prepared before the first put; the target that accepted it is
-- marked present with the file row and the fan-out fills the rest
CREATE TABLE blob_replica (
  content_hash bytea NOT NULL REFERENCES blob(content_hash) ON DELETE CASCADE,
  target       text NOT NULL REFERENCES storage_target(name) ON DELETE CASCADE,
  state        text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','present','failed')),
  attempts     integer NOT NULL DEFAULT 0,
  updated_at   timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (content_hash, target)
);
CREATE INDEX idx_blob_replica_pending ON blob_replica(target, updated_at) WHERE state IN ('pending','failed');
-- Aborted uploads: uncommitted blob rows past the staging grace that no file names are removed (#414).
CREATE INDEX idx_blob_uncommitted ON blob(created_at) WHERE NOT committed;

CREATE FUNCTION artifact_format_valid(p_metadata jsonb) RETURNS boolean LANGUAGE sql IMMUTABLE AS $$
  SELECT COALESCE(jsonb_typeof(p_metadata->'format')='string'
    AND p_metadata->>'format' ~ '^[a-z0-9._/+-]+$'
    AND jsonb_typeof(p_metadata->'format_version')='number'
    AND p_metadata->>'format_version' ~ '^[1-9][0-9]*([.]0+)?$',false)
$$;


CREATE TABLE file (
  id               uuid PRIMARY KEY DEFAULT uuidv7(),
  bucket_id        uuid NOT NULL REFERENCES storage_bucket(entity_id) ON DELETE CASCADE,
  -- Rows are written by the FILE container on completed upload (browser → file container with a core-signed
  -- upload token; no slot, no pending state, no temporary flag). Committed file rows are retained;
  -- current-reference absence never authorizes automatic deletion without first-attachment history.
  -- BUCKET RULE: bucket of an entity = nearest ancestor (inclusive)
  -- with a storage_bucket row (entity_bucket()); every space factory creates one. MOVE RULE: movePost/moveSpace re-bucket
  -- the subtree's files in the move transaction. File IDs, URLs and Yjs locators stay valid, and quota follows the new bucket.
  -- File writers set the file's owner in the same transaction as the direct reference.
  -- The app derives references embedded in text and the collab snapshot.
  content_hash     bytea NOT NULL REFERENCES blob(content_hash), -- independent logical rows share blob bytes
  mime             text NOT NULL,
  size             bigint NOT NULL,
  name             text NOT NULL,
  content_metadata jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (artifact_format_valid(content_metadata)), -- immutable format/version; extracted metadata may grow
  created_by       uuid REFERENCES entity(id) ON DELETE RESTRICT,
  created_at       timestamptz NOT NULL DEFAULT now(),
  touched_at       timestamptz,                    -- explicit staging touch
  -- Attach paths record first attachment so the 24-hour sweep takes only never-attached uploads.
  -- REFERENCED FILES CANNOT BE DELETED: deleteFile removes the row after clearing its references.
  attachment_state text NOT NULL DEFAULT 'never' CHECK (attachment_state IN ('never','attached')),
  -- The one owner of a visual, gallery image, preview, attachment, inline ref, Yjs asset or
  -- document version. Its writers keep AKF01 (the file lives in entity_bucket(owner); cross-bucket embedding is a copy on
  -- the same blob). Download READ comes from this owner, never the bucket owner; NULL means never attached.
  owner_entity_id  uuid REFERENCES entity(id) ON DELETE RESTRICT
);
CREATE INDEX idx_file_created ON file(created_at);
-- Seek expired staging uploads without reading attached files.
CREATE INDEX idx_file_never_attached_age ON file(created_at,id) WHERE attachment_state='never';
CREATE INDEX idx_file_bucket ON file(bucket_id);
CREATE INDEX idx_file_content_hash ON file(content_hash); -- authorizing-carrier byte admission across bucket copies
CREATE INDEX idx_file_owner ON file(owner_entity_id) WHERE owner_entity_id IS NOT NULL;

ALTER TABLE profile
  ADD COLUMN avatar_file_id uuid REFERENCES file(id) ON DELETE RESTRICT,
  ADD COLUMN avatar_alt text,
  ADD COLUMN banner_file_id uuid REFERENCES file(id) ON DELETE RESTRICT,
  ADD COLUMN banner_alt text,
  ADD COLUMN banner_wide_file_id uuid REFERENCES file(id) ON DELETE RESTRICT,
  ADD COLUMN banner_wide_alt text,
  ADD COLUMN card_file_id uuid REFERENCES file(id) ON DELETE RESTRICT,
  ADD COLUMN card_alt text,
  -- A room may have no name (clients name it from its other members); every other profile has one. The type follows
  -- its entity's, which parking and restoring an actor change.
  ADD COLUMN entity_type public.authz_entity_type NOT NULL,
  ADD CONSTRAINT ck_profile_display_name_required CHECK (display_name IS NOT NULL OR entity_type = 'room'),
  ADD FOREIGN KEY (entity_id, entity_type) REFERENCES entity(id, entity_type) ON UPDATE CASCADE ON DELETE CASCADE;
CREATE INDEX idx_profile_avatar_file ON profile(avatar_file_id) WHERE avatar_file_id IS NOT NULL;
CREATE INDEX idx_profile_banner_file ON profile(banner_file_id) WHERE banner_file_id IS NOT NULL;
CREATE INDEX idx_profile_banner_wide_file ON profile(banner_wide_file_id) WHERE banner_wide_file_id IS NOT NULL;
CREATE INDEX idx_profile_card_file ON profile(card_file_id) WHERE card_file_id IS NOT NULL;
-- Mention-candidate prefix: seek matching display names.
CREATE INDEX idx_profile_mention_name ON profile USING spgist (lower(display_name));



CREATE TABLE gallery_item (
  id              uuid PRIMARY KEY DEFAULT uuidv7(),
  owner_entity_id uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE,
  file_id         uuid NOT NULL REFERENCES file(id) ON DELETE RESTRICT,
  sort_order      integer NOT NULL DEFAULT 0,
  alt             text,
  display_name    text,
  aspect_ratio    numeric,
  created_by      uuid REFERENCES entity(id) ON DELETE RESTRICT,
  created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_gallery_item_order ON gallery_item(owner_entity_id, sort_order, id);
CREATE INDEX idx_gallery_item_file ON gallery_item(file_id);

-- references, link-collection items, CTA, social links; file_id set for uploaded documents
CREATE TABLE link (
  admitted_tx xid8,
  id              uuid PRIMARY KEY DEFAULT uuidv7(),
  owner_entity_id uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE,
  role            uuid NOT NULL,
  role_family     text GENERATED ALWAYS AS ('link_role'::text) STORED,
  uri             text NOT NULL,
  title           text,
  description     text,
  file_id         uuid REFERENCES file(id) ON DELETE RESTRICT,
  sort_order      integer NOT NULL DEFAULT 0,
  created_by      uuid REFERENCES entity(id) ON DELETE SET NULL,
  created_at      timestamptz NOT NULL DEFAULT now(),
  FOREIGN KEY (role,role_family) REFERENCES attribute_type(id,kind) ON UPDATE RESTRICT ON DELETE RESTRICT
);
CREATE INDEX idx_link_owner ON link(owner_entity_id, role, sort_order);
CREATE INDEX idx_link_file ON public.link(file_id) WHERE file_id IS NOT NULL;

-- MXC is location metadata, never an authorizing reference. Delete the mapping before
-- deleting its file; an ON DELETE SET NULL cannot leave a usable locator behind.

CREATE FUNCTION face_is_fixed(p_options jsonb) RETURNS boolean LANGUAGE sql IMMUTABLE AS $$
  SELECT COALESCE(p_options ? 'face',false)
$$;

CREATE FUNCTION link_role_user_visible(p_role uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT COALESCE((SELECT (link_behavior).user_visible FROM attribute_type
  WHERE id=p_role AND kind='link_role'),false)
$$;

CREATE FUNCTION public.link_role_reference_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE referenced_ text;
BEGIN
 IF TG_TABLE_NAME='post_kind' THEN
  referenced_:=NEW.options#>>'{content,role}';
  IF referenced_ IS NOT NULL THEN
   PERFORM id FROM attribute_type WHERE kind='link_role' AND namespace='core.link_role'
    AND name=referenced_;
   IF NOT FOUND THEN RAISE EXCEPTION 'undeclared content link role' USING ERRCODE='AKF03'; END IF;
  END IF;
  RETURN NEW;
 END IF;
 IF OLD.kind='link_role' AND (TG_OP='DELETE' OR NEW.id IS DISTINCT FROM OLD.id
   OR NEW.kind IS DISTINCT FROM OLD.kind OR NEW.namespace IS DISTINCT FROM OLD.namespace
   OR NEW.name IS DISTINCT FROM OLD.name OR NEW.link_role_key IS DISTINCT FROM OLD.link_role_key) THEN
  IF OLD.link_role_key IS NOT NULL OR EXISTS(SELECT FROM link WHERE role=OLD.id)
     OR EXISTS(SELECT FROM post_kind WHERE options#>>'{content,role}'=OLD.name) THEN
   RAISE EXCEPTION 'referenced link-role identity is immutable' USING ERRCODE='AKF03'; END IF;
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END $$;

CREATE TRIGGER link_role_reference BEFORE DELETE OR UPDATE ON attribute_type
 FOR EACH ROW EXECUTE FUNCTION public.link_role_reference_guard();

CREATE OR REPLACE FUNCTION public.trg_link_role()
RETURNS trigger LANGUAGE plpgsql SECURITY INVOKER SET search_path=pg_catalog,public AS $$
DECLARE old_key_ public.link_role_key; new_key_ public.link_role_key;
BEGIN
  SELECT link_role_key INTO new_key_ FROM attribute_type WHERE id=NEW.role AND kind='link_role';
  IF NOT FOUND THEN
    RAISE EXCEPTION 'undeclared link role %',NEW.role USING ERRCODE='AKF03';
  END IF;
  IF TG_OP='UPDATE' THEN SELECT link_role_key INTO old_key_ FROM attribute_type WHERE id=OLD.role; END IF;
  -- Association fixes the location identity. Retirement deletes it; role/URI changes
  -- cannot be used to escape the original room/file binding via a second UPDATE.
  IF TG_OP='UPDATE' AND (old_key_='mxc_avatar' OR (old_key_='mxc'
     AND EXISTS(SELECT 1 FROM entity WHERE id=OLD.owner_entity_id AND entity_type='room')))
     AND (NEW.owner_entity_id IS DISTINCT FROM OLD.owner_entity_id
       OR NEW.file_id IS DISTINCT FROM OLD.file_id OR NEW.role IS DISTINCT FROM OLD.role
       OR NEW.uri IS DISTINCT FROM OLD.uri OR NEW.id IS DISTINCT FROM OLD.id) THEN
    RAISE EXCEPTION 'associated MXC identity is immutable' USING ERRCODE='AKF04';
  END IF;
  IF new_key_='mxc_avatar' THEN
    IF NOT EXISTS(SELECT 1 FROM profile p WHERE p.entity_id=NEW.owner_entity_id
         AND p.avatar_file_id=NEW.file_id) THEN
      RAISE EXCEPTION 'avatar locator requires the owner profile avatar file' USING ERRCODE='AKF04'; END IF;
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER link_role BEFORE INSERT OR UPDATE OF id,role,owner_entity_id,file_id,uri ON link
  FOR EACH ROW EXECUTE FUNCTION trg_link_role();

-- ----------------------------------------------------------------------------
-- 4. ACTORS   (entity_type_config.is_actor = true; profile via profile table)
-- ----------------------------------------------------------------------------

CREATE TABLE "user" (
  id                 uuid PRIMARY KEY,
  email_verified     boolean NOT NULL DEFAULT false,
  terms              boolean NOT NULL DEFAULT false,
  password_credential_updated_at timestamp without time zone,
  email              text NOT NULL UNIQUE,
  first_name         text,
  last_name          text,
  phone              text, -- language is a core.user_settings key
  status             text NOT NULL DEFAULT 'active',  -- suspended retains the anonymous principal set; parking removes this specialization
  last_seen_at       timestamptz,
  machine public.authz_lifecycle_machine NOT NULL DEFAULT 'user' CHECK (machine='user'),
  entity_type public.authz_entity_type NOT NULL DEFAULT 'user' CHECK (entity_type='user'),
  FOREIGN KEY (id,entity_type) REFERENCES entity(id,entity_type) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
);

CREATE TABLE identity_binding (
  actor_id uuid NOT NULL REFERENCES entity(id) ON DELETE RESTRICT,
  provider text NOT NULL,
  external_id text NOT NULL,
  state text NOT NULL CHECK (state IN ('bound','unconfirmed','deleted')),
  bound_at timestamptz NOT NULL,
  deleted_at timestamptz,
  provider_confirmed boolean NOT NULL DEFAULT false,
  sessions_not_before timestamptz, -- a parked identity never re-admits a pre-park session.
  platform_sessions_not_before timestamptz, -- a support reset ends earlier first-party sign-ins.
  credential_types text[],
  oidc_providers text[],
  PRIMARY KEY (provider,external_id),
  CHECK ((state='deleted') = (deleted_at IS NOT NULL)),
  machine public.authz_lifecycle_machine NOT NULL DEFAULT 'identity_binding' CHECK (machine='identity_binding'),
  capture_cursor bigint -- the last Kratos capture notice whose second-factor changes were told; NULL until one is.
);
CREATE INDEX idx_identity_binding_actor ON identity_binding(actor_id);
CREATE UNIQUE INDEX uq_identity_binding_live_actor ON identity_binding(actor_id,provider) WHERE state<>'deleted';

CREATE TABLE organization (
  id             uuid PRIMARY KEY,
  legal_name     text,
  domain         text,
  website        text,
  contact_email  text,
  verification_state text NOT NULL DEFAULT 'not_verified',   -- lifecycle_state kind 'organization:verification'
  verification_requested_at timestamptz,
  verified_at    timestamptz,
  verified_by    uuid REFERENCES entity(id) ON DELETE RESTRICT,
  status         text NOT NULL DEFAULT 'active', -- lifecycle_state kind 'organization:status'
  status_machine public.authz_lifecycle_machine NOT NULL DEFAULT 'organization:status' CHECK (status_machine='organization:status'),
  verification_machine public.authz_lifecycle_machine NOT NULL DEFAULT 'organization:verification' CHECK (verification_machine='organization:verification'),
  entity_type public.authz_entity_type NOT NULL DEFAULT 'organization' CHECK (entity_type='organization'),
  FOREIGN KEY (id,entity_type) REFERENCES entity(id,entity_type) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
); -- user.language and organization.allow_space_invitations are core.user_settings / core.org_settings keys
CREATE INDEX idx_organization_verified_by ON organization(verified_by);

-- registry of AI engines: dispatch subject + what the engine supports (drives client settings cards); a new engine = a row + a deployment
CREATE TABLE ai_engine (
  name         text PRIMARY KEY,                    -- expert | generic | guidance | openai_assistant | ...
  subject      text,                                 -- NULL for disabled catalogue-only engines
  capabilities jsonb NOT NULL DEFAULT '{}',          -- {history, prompt_graph, external_config, ingest, models[]}
  enabled      boolean NOT NULL DEFAULT true,
  CONSTRAINT ai_engine_enabled_route CHECK (NOT enabled OR nullif(btrim(subject),'') IS NOT NULL)
);

-- encrypted secrets owned by an entity (external engine API keys, ...); travel as refs, never on the bus
CREATE TABLE secret (
  id              uuid PRIMARY KEY DEFAULT uuidv7(),
  owner_entity_id uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE,
  kind            text NOT NULL,
  ciphertext      bytea NOT NULL,
  created_at      timestamptz NOT NULL DEFAULT now(),
  rotated_at      timestamptz
);
CREATE INDEX idx_secret_owner ON secret(owner_entity_id, kind);

-- Where a VC, pack or hub is discoverable, paired with listed; never affects READ.
CREATE TYPE public.discovery_scope AS ENUM ('public','own_organization','direct_link');

-- An AI persona is an entity under the ai_server node, not an actor; its secrets are
-- secret rows it owns.
CREATE TABLE ai_persona (
  id                    uuid PRIMARY KEY,
  engine                text NOT NULL REFERENCES ai_engine(name) ON DELETE RESTRICT,
  config                jsonb NOT NULL DEFAULT '{}',  -- {model, prompts[], prompt_graph, external:{assistant_id, secret_id}}
  knowledge_ingested_at timestamptz,
  entity_type public.authz_entity_type NOT NULL DEFAULT 'ai_persona' CHECK (entity_type='ai_persona'),
  FOREIGN KEY (id,entity_type) REFERENCES entity(id,entity_type) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
);

-- EVERY non-human actor: virtual contributors, the platform assistant, service clients, bots
-- The persona configuration lives on ai_persona; who may read a VC is its who_may_read fact.
CREATE TABLE agent (
  id                    uuid PRIMARY KEY,
  kind                  public.authz_agent_kind NOT NULL,
  ai_persona_id         uuid REFERENCES ai_persona(id) ON DELETE RESTRICT, -- NULL for the service agents
  knowledge_kind        text CHECK (knowledge_kind IN ('space','external','none','other')),
  knowledge_entity_id   uuid REFERENCES entity(id) ON DELETE NO ACTION DEFERRABLE INITIALLY IMMEDIATE, -- may be deferred while creating a VC and its owned knowledge base
  listed                boolean NOT NULL DEFAULT false,
  discovery_scope       public.discovery_scope NOT NULL DEFAULT 'public',
  status                text NOT NULL DEFAULT 'initializing', -- lifecycle_state kind 'agent'; disabled = only the audiences declared for its kind
  CONSTRAINT agent_knowledge_pair CHECK (CASE WHEN knowledge_kind='space'
    THEN knowledge_entity_id IS NOT NULL ELSE knowledge_entity_id IS NULL END),
  machine public.authz_lifecycle_machine NOT NULL DEFAULT 'agent' CHECK (machine='agent'),
  entity_type public.authz_entity_type NOT NULL CHECK (entity_type IN ('service_actor','virtual_contributor')),
  FOREIGN KEY (id,entity_type) REFERENCES entity(id,entity_type) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
);

-- Seek the existing KNOWLEDGE_USERS relation by its selected entity.
CREATE INDEX idx_agent_knowledge_entity ON agent(knowledge_entity_id) WHERE knowledge_entity_id IS NOT NULL;


-- billing/hosting container; spine child of a user or organization
CREATE TABLE account (
  id                       uuid PRIMARY KEY,
  entity_type public.authz_entity_type NOT NULL DEFAULT 'account' CHECK (entity_type='account'),
  FOREIGN KEY (id,entity_type) REFERENCES entity(id,entity_type) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
);

-- guest actor minted per share-link session
CREATE TABLE guest (
  id           uuid PRIMARY KEY,
  session_ref  text NOT NULL,
  display_name text NOT NULL,
  expires_at   timestamptz NOT NULL,
  entity_type public.authz_entity_type NOT NULL DEFAULT 'guest' CHECK (entity_type='guest'),
  FOREIGN KEY (id,entity_type) REFERENCES entity(id,entity_type) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
);

CREATE INDEX idx_guest_access_expiry ON guest(expires_at);

CREATE TABLE parked_actor (
  id          uuid PRIMARY KEY,
  parked_from public.authz_entity_type NOT NULL REFERENCES entity_type_config(entity_type) ON DELETE RESTRICT,
  mode        text NOT NULL CHECK (mode IN ('scrub','kept')),
  status      text NOT NULL DEFAULT 'parked' CHECK (status='parked'),
  parked_at   timestamptz NOT NULL,
  parked_by   uuid NOT NULL REFERENCES entity(id) ON DELETE RESTRICT,
  reason      text,
  verified_by uuid REFERENCES entity(id) ON DELETE RESTRICT,
  retained    jsonb NOT NULL DEFAULT '{}',
  CONSTRAINT parked_actor_check1 CHECK (mode<>'scrub' OR (retained='{}'::jsonb AND verified_by IS NULL)),
  CONSTRAINT parked_actor_check2 CHECK (parked_from='organization'::public.authz_entity_type OR verified_by IS NULL),
  CONSTRAINT parked_actor_check3 CHECK (parked_from<>'guest'::public.authz_entity_type OR mode='kept'),
  machine public.authz_lifecycle_machine NOT NULL DEFAULT 'parked_actor' CHECK (machine='parked_actor'),
  entity_type public.authz_entity_type NOT NULL DEFAULT 'parked_actor' CHECK (entity_type='parked_actor'),
  FOREIGN KEY (id,entity_type) REFERENCES entity(id,entity_type) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
);
CREATE INDEX idx_parked_actor_source ON parked_actor(parked_from);
CREATE INDEX idx_parked_actor_parker ON parked_actor(parked_by);
CREATE INDEX idx_parked_actor_verifier ON parked_actor(verified_by);

-- personal / service credentials for non-browser access (MCP keys, client_credentials)
CREATE TABLE api_key (
  id           uuid PRIMARY KEY DEFAULT uuidv7(),
  actor_id     uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE,
  name         text NOT NULL,
  key_hash     bytea NOT NULL UNIQUE CHECK (octet_length(key_hash)=32), -- SHA-256 of the plaintext
  scopes       text[] NOT NULL DEFAULT '{}',        -- app-layer narrowing only
  expires_at   timestamptz,
  revoked_at   timestamptz,
  revoked_by   uuid REFERENCES entity(id) ON DELETE SET NULL,
  last_used_at timestamptz,
  last_used_from_ip inet,
  created_at   timestamptz NOT NULL DEFAULT now(),
  description  text
);
CREATE INDEX idx_api_key_actor ON api_key(actor_id) WHERE revoked_at IS NULL;

-- api_key_revocation is dropped; revocation is api_key.revoked_by.


-- actor_matrix is dropped.

-- ----------------------------------------------------------------------------
-- 5. SPACE, POST, DOCUMENT, ROOM, REFERENCES
-- ----------------------------------------------------------------------------

CREATE TYPE public.parent_rights_policy AS ENUM ('inherit','closed','registered');

-- A space has no kind (knowledge_base, innovation_pack, innovation_hub and forum are
-- entity types); its status (fact visibility) and typed switches are entity_fact rows; hub and pack carriers moved to
-- their tables.
CREATE TABLE space (
  id                 uuid PRIMARY KEY,
  account_id         uuid REFERENCES account(id) ON DELETE NO ACTION, -- REQUIRED at L0 (root space), FORBIDDEN deeper (trigger); NO ACTION = statement-end check (deletePreflight names hosted spaces)
  current_stage_id   uuid REFERENCES choice(id) ON DELETE SET NULL,
  sort_order         integer NOT NULL DEFAULT 0,
  pinned             boolean NOT NULL DEFAULT false,
  origin_template_id uuid REFERENCES entity(id) ON DELETE SET NULL,
  origin_captured_at timestamptz,                     -- template capture instant used by this independent instance
  settings           jsonb NOT NULL DEFAULT '{}',    -- content settings: join policy, form, sort mode and limits
  updated_at         timestamptz NOT NULL DEFAULT now(),
  entity_type public.authz_entity_type NOT NULL DEFAULT 'space' CHECK (entity_type='space'),
  FOREIGN KEY (id,entity_type) REFERENCES entity(id,entity_type) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
);
CREATE INDEX idx_space_account ON space(account_id);

-- Packs and hubs are parented on their hosting account; curated hub
-- items stay entity_reference role item rows.
CREATE TABLE innovation_pack (
  id              uuid PRIMARY KEY,
  listed          boolean NOT NULL DEFAULT false,
  discovery_scope public.discovery_scope NOT NULL DEFAULT 'public',
  entity_type public.authz_entity_type NOT NULL DEFAULT 'innovation_pack' CHECK (entity_type='innovation_pack'),
  FOREIGN KEY (id,entity_type) REFERENCES entity(id,entity_type) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
);
CREATE TABLE innovation_hub (
  id              uuid PRIMARY KEY,
  subdomain       text NOT NULL UNIQUE,
  listed          boolean NOT NULL DEFAULT false,
  discovery_scope public.discovery_scope NOT NULL DEFAULT 'public',
  entity_type public.authz_entity_type NOT NULL DEFAULT 'innovation_hub' CHECK (entity_type='innovation_hub'),
  FOREIGN KEY (id,entity_type) REFERENCES entity(id,entity_type) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
);

-- choice set of post content / response kinds (data, not code)
-- No handler column; each kind's Go handler is registered under its kind in internal/kind.
CREATE TABLE post_kind (
  kind            public.authz_entity_kind PRIMARY KEY,
  role            text NOT NULL CHECK (role IN ('content','response','both')),
  content_table   text,                             -- 'document','link','gallery_item','label', NULL = none/computed
  templatable     boolean NOT NULL DEFAULT true,
  has_room      boolean NOT NULL DEFAULT true,
  live_collab     boolean NOT NULL DEFAULT false,
  computed        boolean NOT NULL DEFAULT false,   -- contributors/spaces collections: read-time
  options         jsonb NOT NULL DEFAULT '{}' -- kind-level declarations; link content selects role with exact cardinality, never settings validation keywords
);

-- the recursive content node: top-level post (parent = space) or response (parent = post)
-- status (fact draft_filter) and comments_enabled (fact comments_enabled) are entity_fact rows;
-- response_read_mode is gone.
CREATE TABLE post (
  id                 uuid PRIMARY KEY,
  stage_id           uuid REFERENCES choice(id) ON DELETE NO ACTION, -- tab/phase or task column: the core.stage choice_set of the nearest owning ancestor (else the nearest space); reflow trigger below
  content_kind       public.authz_entity_kind NOT NULL REFERENCES post_kind(kind),
  response_kind      public.authz_entity_kind REFERENCES post_kind(kind),                        -- NULL = no responses
  response_policy    jsonb NOT NULL DEFAULT '{}',   -- {who:'members'|'admins', accept_new:bool, comments_on_responses:bool, read:'all'|'admins'|'own', max_per_contributor:positive|null, allowed_document_types:[doc_type]}; schema in attribute_type entity_type/post.response_policy
  response_defaults  jsonb,                          -- inline blueprint for new responses
  sort_order         integer NOT NULL DEFAULT 0,
  published_at       timestamptz,
  published_by       uuid REFERENCES entity(id), -- NULL while a draft, required once published
  starts_at          timestamptz,                    -- timed event (content_kind = 'event'): instant pair + IANA timezone
  ends_at            timestamptz,
  starts_on          date,                           -- all-day event: calendar-date pair (never an instant; no DST/zone drift)
  ends_on            date,
  timezone           text,                           -- IANA zone of a timed event (display, recurrence expansion)
  due_at             timestamptz,                    -- task deadline (content_kind = 'task'); never overloads starts_at
  location           text,
  roll_up            boolean NOT NULL DEFAULT false, -- event visible on parent space calendars
  origin_template_id uuid,                           -- soft ref: survives template deletion (usage history)
  origin_captured_at timestamptz,                     -- template capture instant used by this independent instance
  settings           jsonb NOT NULL DEFAULT '{}',   -- kind-specific: contributors {types,default_type,view,map}, spaces {selection}; CTA = link row, poll = choice_set.settings; form answers = core.form_answers section
  updated_at         timestamptz NOT NULL DEFAULT now(),   -- exactly one schedule shape
  CONSTRAINT post_check1 CHECK ((starts_at IS NULL) = (ends_at IS NULL) OR ends_at IS NULL),
  CONSTRAINT post_check2 CHECK (starts_on IS NOT NULL OR ends_on IS NULL),
  CONSTRAINT post_check CHECK (content_kind<>'event'::public.authz_entity_kind
    OR ((starts_at IS NOT NULL)<>(starts_on IS NOT NULL))),
  CONSTRAINT post_published_by_required CHECK (published_at IS NULL OR published_by IS NOT NULL),
  CONSTRAINT post_response_read_typed CHECK (NOT response_policy ? 'read'),
  entity_type public.authz_entity_type NOT NULL DEFAULT 'post' CHECK (entity_type='post'),
  FOREIGN KEY (id,entity_type) REFERENCES entity(id,entity_type) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
);
CREATE INDEX idx_post_stage_order ON post(stage_id, sort_order);
CREATE INDEX idx_post_schedule ON post(starts_at) WHERE content_kind = 'event';
CREATE INDEX idx_post_schedule_day ON post(starts_on) WHERE content_kind = 'event';
CREATE INDEX idx_post_due ON post(due_at) WHERE due_at IS NOT NULL;
-- responses per contributor (max_per_contributor) is enforced in the factory; this index makes the check O(1)
CREATE INDEX idx_entity_parent_creator ON entity(parent_id, created_by) WHERE entity_type = 'post';

-- live-edited body outside Postgres (collab-service / file-service); first-class spine entity: child of a post (its content) or of any container
-- update_policy is the
-- content_update fact.
CREATE TABLE document (
  content_admitted_tx xid8,
  id                 uuid PRIMARY KEY,
  doc_type           public.authz_entity_kind NOT NULL,
  role               text NOT NULL DEFAULT 'content' CHECK (role IN ('content','response_default','standalone')), -- slot in a post, or standalone in a container
  content_file_id    uuid REFERENCES file(id) ON DELETE RESTRICT, -- current snapshot as a quota-counted file in the owner's bucket (yjs and wopi alike); NULL until first save; a referenced snapshot is never swept (RESTRICT surfaces any race as an error, not a null)
  preview_file_id    uuid REFERENCES file(id) ON DELETE RESTRICT,
  content_version    bigint NOT NULL DEFAULT 0,      -- 0 = body not yet seeded (editor waits; openDocument re-enqueues the seed); snapshot PUT is a compare-and-set on this value (If-Match → 409 + current)
  snapshot_version   bigint NOT NULL DEFAULT 0,
  settings           jsonb NOT NULL DEFAULT '{}',    -- {preview:{mode auto|custom|fixed, x,y,w,h}, original_mime}
  draft_expires_at   timestamptz,                    -- create-then-open: set until the owning form is submitted; bumped by openDocument and the snapshot PUT; swept when past AND updated_at < now() - ttl
  -- Unused source lineage is absent; provenance remains on entity.
  sort_order         integer NOT NULL DEFAULT 0,     -- ordering inside a non-post container
  wopi_lock          text,                           -- WOPI Lock/Unlock/RefreshLock id; PutFile = the CAS + lock equality; delete/replace conflict while held
  wopi_lock_expires_at timestamptz,
  wopi_lock_acquired_at timestamptz,                -- when the current WOPI lock was first taken (the imported locks.created_at; MaxLockLifetime takeover)
  updated_at         timestamptz NOT NULL DEFAULT now(),
  entity_type public.authz_entity_type NOT NULL DEFAULT 'document' CHECK (entity_type='document'),
  preview_retry_at   timestamptz,                    -- NULL = eligible, infinity = refused until a new revision
  CONSTRAINT document_doc_type_check CHECK (
  doc_type IN ('excalidraw','richtext','office_text','office_sheet','office_slides','office_drawing','pdf')),
  FOREIGN KEY (id,entity_type) REFERENCES entity(id,entity_type) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
);
CREATE INDEX idx_document_draft ON document(draft_expires_at) WHERE draft_expires_at IS NOT NULL;
-- Seek each supported order, including the last, unprofiled part of name order.
CREATE INDEX idx_entity_mcp_document_recent ON entity(updated_at DESC,id) WHERE entity_type='document';
CREATE INDEX idx_entity_mcp_document_oldest ON entity(updated_at,id) WHERE entity_type='document';
CREATE INDEX idx_profile_mcp_document_name ON profile(display_name,entity_id);
CREATE INDEX idx_document_mcp_whiteboard_id ON document(id) WHERE doc_type='excalidraw';
CREATE INDEX idx_document_content_file ON public.document(content_file_id) WHERE content_file_id IS NOT NULL;
CREATE INDEX idx_document_missing_collaboration_preview ON document(preview_retry_at,id)
 WHERE doc_type IN ('excalidraw','richtext') AND content_file_id IS NOT NULL AND preview_file_id IS NULL;
CREATE INDEX idx_document_preview_file ON document(preview_file_id) WHERE preview_file_id IS NOT NULL;

-- The file container issues and validates its own WOPI access tokens.
CREATE TABLE access_tokens (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  token       varchar(128) NOT NULL,
  file_id     uuid NOT NULL REFERENCES file(id) ON DELETE RESTRICT,
  actor_id    uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE,
  actor_name  varchar(255) NOT NULL DEFAULT '',
  permissions varchar(50) NOT NULL,
  expires_at  timestamptz NOT NULL,
  created_at  timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT uq_access_tokens_token UNIQUE (token)
);
CREATE INDEX idx_access_tokens_file_id ON access_tokens(file_id);
CREATE INDEX idx_access_tokens_expires_at ON access_tokens(expires_at);


-- local anchor of a Matrix room; the room's owner is entity.parent_id (post/space/conversation)
CREATE TABLE room (
  id             uuid PRIMARY KEY,
  kind           public.authz_entity_kind NOT NULL, -- no Matrix id or alias column; both derive from the room UUID
  pair_key       text,                               -- direct rooms: sorted actor-id pair; one DM per pair
  state          text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','provisioned','failed')),   -- room retirement is snapshotted into the delete tx's outbox payload; no tombstoned state
  settings       jsonb NOT NULL DEFAULT '{}',        -- {listed, member_power}; world_readable is NOT stored — derived at projection time (room state = f(verdict))
  message_count   integer NOT NULL DEFAULT 0,        -- maintained by the AS observer (idempotent on event id); cache of Matrix truth
  last_message_at timestamptz,
  provisioned_at timestamptz,
  CONSTRAINT room_kind_check CHECK (kind IN ('comments','updates','direct','group')),
  entity_type public.authz_entity_type NOT NULL DEFAULT 'room' CHECK (entity_type='room'),
  -- A direct or group room's change mark (#325; train:sync-fanout direction of 2026-12-29): the last transaction that
  -- changed what a sync shows of the room without a message row, such as its name, a member's role, display name or
  -- avatar, or a reader's tags.
  change_tx      xid8,
  FOREIGN KEY (id,entity_type) REFERENCES entity(id,entity_type) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
);

CREATE UNIQUE INDEX uq_room_direct_pair ON room(pair_key) WHERE kind = 'direct';

-- One whole-conversation binding; content reply chains use room_agent_reply.
CREATE TABLE room_agent (
  room_id    uuid PRIMARY KEY REFERENCES room(id) ON DELETE CASCADE,
  agent_id     uuid NOT NULL REFERENCES agent(id) ON DELETE CASCADE,
  external_ref text,                                 -- engine-side thread/continuation id, write-once between resets
  created_at   timestamptz NOT NULL DEFAULT now(),
  reset_at     timestamptz                            -- invocations created at or before this cutoff cannot resume this binding
);

-- one row per engine call, written in the same transaction as its outbox entry; result routing, idempotent reply, usage accounting
CREATE TABLE ai_invocation (
  id            uuid PRIMARY KEY,                    -- command/completion business identity; the outbox owns Nats-Msg-Id
  agent_id      uuid NOT NULL REFERENCES entity(id) ON DELETE RESTRICT,
  on_behalf_of  uuid NOT NULL REFERENCES entity(id) ON DELETE RESTRICT,
  operation     text NOT NULL CHECK (operation IN ('query','ingest')),
  target_id     uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE,
  account_id    uuid NOT NULL REFERENCES entity(id) ON DELETE RESTRICT,
  status        text NOT NULL DEFAULT 'pending',                -- lifecycle_state kind 'ai_invocation'
  proposal      jsonb,                               -- proposed write set awaiting the user's confirmation (assistant)
  usage         jsonb,                               -- {tokens_in, tokens_out, model}
  error         text,
  created_at    timestamptz NOT NULL DEFAULT now(),
  finished_at   timestamptz,
  machine public.authz_lifecycle_machine NOT NULL DEFAULT 'ai_invocation' CHECK (machine='ai_invocation')
);
CREATE INDEX idx_ai_invocation_account_month ON ai_invocation(account_id, created_at DESC);
CREATE INDEX idx_ai_invocation_target ON ai_invocation(target_id) WHERE status IN ('pending','running');
CREATE INDEX idx_ai_invocation_finished ON ai_invocation(finished_at) WHERE status IN ('done','failed'); -- retention sweep (#413)

-- matrix_reflection is dropped.

-- curated lists: homepage spaces/packs/VCs, manual collections, contributors selection
CREATE TABLE entity_reference (
  owner_entity_id  uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE,
  target_entity_id uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE,
  role             text NOT NULL DEFAULT 'item',
  -- The role is a declared entity_reference.role attribute row, as link roles reference theirs
  role_namespace   text GENERATED ALWAYS AS ('entity_reference.role'::text) STORED,
  sort_order       integer NOT NULL DEFAULT 0,
  created_at       timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (owner_entity_id, role, target_entity_id),
  FOREIGN KEY (role_namespace,role) REFERENCES attribute_type(namespace,name) ON UPDATE RESTRICT ON DELETE RESTRICT
);
CREATE INDEX idx_entity_reference_target ON entity_reference(target_entity_id,role,owner_entity_id);

-- ----------------------------------------------------------------------------
-- 6. AUTHORIZATION: typed held assignments and authz-v0.1 declarations.
-- ----------------------------------------------------------------------------

CREATE TABLE credential (
  id             uuid PRIMARY KEY DEFAULT uuidv7(),
  actor_id       uuid NOT NULL,
  resource_id    uuid NOT NULL,
  role           public.authz_credential_role NOT NULL,
  issued_by      uuid REFERENCES entity(id) ON DELETE SET NULL,
  granted_via    uuid,                                           -- soft ref: membership_request | attestation (no share_link)
  expires_at     timestamptz,
  created_at     timestamptz NOT NULL DEFAULT now(),
  -- The holder's and the resource's entity types, set by credential_00_fill_types; the
  -- composite keys keep them equal to entity, and ON UPDATE CASCADE follows an in-place type change (tombstone, parking).
  actor_type     public.authz_entity_type NOT NULL,
  resource_type  public.authz_entity_type NOT NULL,
  UNIQUE (actor_id, role, resource_id),
  FOREIGN KEY (actor_id, actor_type) REFERENCES entity(id, entity_type) ON UPDATE CASCADE ON DELETE CASCADE,
  FOREIGN KEY (resource_id, resource_type) REFERENCES entity(id, entity_type) ON UPDATE CASCADE ON DELETE CASCADE
);
-- holders of (resource, role) of one holder type; its (resource_id, role) prefix serves every holder lookup
CREATE INDEX credential_holders_typed ON credential(resource_id, role, actor_type, actor_id);
-- an actor's credentials of a role on resources of one type
CREATE INDEX credential_held_typed ON credential(actor_id, role, resource_type, resource_id);
CREATE INDEX credential_granted_via ON credential(granted_via) WHERE granted_via IS NOT NULL;
CREATE INDEX idx_credential_access_expiry ON credential(expires_at) WHERE expires_at IS NOT NULL;

-- type-level defaults; resource_id NOT NULL = per-resource overlay (custom roles per space), read via COALESCE in the verdict
CREATE TABLE credential_allowed_role (
  resource_type public.authz_entity_type NOT NULL REFERENCES entity_type_config(entity_type),
  resource_id   uuid REFERENCES entity(id) ON DELETE CASCADE,
  role          public.authz_credential_role NOT NULL,
  actor_type    public.authz_actor_selector NOT NULL DEFAULT ROW('any',NULL)::public.authz_actor_selector,           -- user|organization|virtual_contributor|guest|audience|service_actor|'*'
  entry_modes   public.authz_entry_mode[] NOT NULL DEFAULT '{}'::public.authz_entry_mode[],        -- join|apply|invite|present allowed for this (role, actor_type); present = wallet credential matching the space's DCQL
  grant_privilege public.authz_privilege NOT NULL DEFAULT 'GRANT',  -- add the role
  revoke_privilege public.authz_privilege NOT NULL DEFAULT 'GRANT', -- remove the role
  min_holders   integer,
  max_holders   integer,
  count_scope   public.authz_count_scope NOT NULL DEFAULT 'actor_type'::public.authz_count_scope CHECK (count_scope IN ('actor_type','role')), -- max_holders counted per actor type or across all actor types of the role
  acts_for      boolean NOT NULL DEFAULT false,      -- holding this role on a principal-capable actor expands that actor into the holder's principal set
  principal_roles public.authz_relation[] DEFAULT '{}'::public.authz_relation[],               -- NULL inherits actor-kind options.principal_roles; {} explicitly denies agency
  parent_types  public.authz_entity_type[],                              -- NULL = any parent; audience grants on spaces require a platform parent (root only)
  blocked_settings public.authz_content_marker[] NOT NULL DEFAULT '{}'::public.authz_content_marker[],     -- cumulative safety floor across matching rows; overlays cannot silently remove draft protection
  -- Early row-local rejection only; credential_effective_privacy_floor_no_minimum
  -- validates the cross-row union, including empty overlays that inherit a blocked floor.
  CHECK (min_holders IS NULL OR cardinality(blocked_settings)=0),
  options       jsonb NOT NULL DEFAULT '{}',
  requires_entry_role public.authz_relation,
  -- The holder must hold the same role on the resource's parent.
  requires_same_role_in_parent boolean NOT NULL DEFAULT false,
  CONSTRAINT authz_principal_role_array CHECK (
  (principal_roles IS NULL OR cardinality(principal_roles)=0 OR array_ndims(principal_roles)=1)
  AND array_position(principal_roles,NULL) IS NULL AND NOT options ? 'requires_entry_role'),
  CONSTRAINT credential_blocked_markers_valid CHECK (
  (cardinality(blocked_settings)=0 OR array_ndims(blocked_settings)=1) AND array_position(blocked_settings,NULL) IS NULL),
  CONSTRAINT credential_actor_selector_valid CHECK (public.authz_actor_selector_valid(actor_type)),
  CONSTRAINT credential_role_limit_json_retired CHECK (NOT options ? 'max_holders_option'),
  invitation_capacity_outcome public.authz_membership_invite_outcome,
  CONSTRAINT credential_invitation_capacity_outcome_valid CHECK (
    invitation_capacity_outcome IS NULL OR invitation_capacity_outcome IN (
      'ORGANIZATION_LEAD_ROLE_LIMIT_REACHED'::public.authz_membership_invite_outcome,
      'EXTRA_ROLE_LIMIT_REACHED'::public.authz_membership_invite_outcome)),
  holder_floor public.authz_holder_floor NOT NULL,
  CONSTRAINT credential_holder_floor_valid CHECK (
    holder_floor='immediate'::public.authz_holder_floor OR COALESCE(
      min_holders>=1 AND min_holders<=max_holders AND max_holders=1
        AND count_scope='role'::public.authz_count_scope,false)),
  CONSTRAINT credential_capacity_options_valid CHECK (
    jsonb_typeof(options)='object'
    AND options-ARRAY['direct_grant','invitation_target_setting','roster_source']='{}'::jsonb
    AND (NOT options ? 'roster_source' OR jsonb_typeof(options->'roster_source')='boolean')
    AND (NOT options ? 'invitation_target_setting' OR COALESCE(
      jsonb_typeof(options->'invitation_target_setting')='object'
      AND (options->'invitation_target_setting')-ARRAY['namespace','name','path']='{}'::jsonb
      AND jsonb_typeof(options#>'{invitation_target_setting,namespace}')='string'
      AND jsonb_typeof(options#>'{invitation_target_setting,name}')='string'
      AND jsonb_typeof(options#>'{invitation_target_setting,path}')='array',false))
    AND (NOT options ? 'direct_grant' OR COALESCE(
      jsonb_typeof(options->'direct_grant')='object'
      AND (options->'direct_grant')-'new_holder'='{}'::jsonb
      AND options#>>'{direct_grant,new_holder}' IN ('subspace_only','never','same_account_at_root'),false))),
  invitation_target_binding public.authz_invitation_target_binding NOT NULL,
  CONSTRAINT credential_invitation_target_json_retired CHECK (NOT options ? 'invitation_target_setting'),
  CONSTRAINT credential_invitation_target_owner CHECK (
    invitation_target_binding='none'::public.authz_invitation_target_binding OR
      ((actor_type).mode='exact' AND (actor_type).entity_type='organization'::public.authz_entity_type)),
  direct_grant_new_holder public.authz_direct_grant_new_holder NOT NULL,
  CONSTRAINT credential_direct_placement_json_retired CHECK(NOT options ? 'direct_grant'),
  holders_read_privilege public.authz_privilege,
  CONSTRAINT platform_holders_read_required CHECK (
    resource_type<>'platform' OR holders_read_privilege IS NOT NULL
  )
);
-- The key includes parent_types, so top-level and subspace rows of one role coexist.
CREATE UNIQUE INDEX uq_credential_allowed_role ON credential_allowed_role(resource_type,role,resource_id,actor_type,parent_types) NULLS NOT DISTINCT;
-- Issued typed role, capacity and placement functions.


CREATE INDEX credential_allowed_role_bound_agency
  ON public.credential_allowed_role(resource_type,resource_id,actor_type,role)
  WHERE acts_for;

-- A role lookup asks for a resource, role and actor selector. The same key
-- represents a type default with a null resource, distinct from every UUID.
CREATE TYPE public.authz_credential_role_key AS (
  resource uuid, role public.authz_credential_role, actor_type public.authz_actor_selector
);
-- Keep the resource type in each indexed key. Independent type and key arrays
-- would also fetch the defaults for other types in a mixed request.
CREATE TYPE public.authz_credential_role_match AS (
  resource_type public.authz_entity_type, resource uuid, role public.authz_credential_role, actor_type public.authz_actor_selector
);
CREATE INDEX credential_allowed_role_selection ON public.credential_allowed_role
  ((ROW(resource_type,resource_id,role,actor_type)::public.authz_credential_role_match));

CREATE FUNCTION public.authz_credential_role_selection(p_keys public.authz_credential_role_key[],p_agency boolean,
  p_details boolean DEFAULT true)
RETURNS TABLE(demand public.authz_credential_role_key, policy public.credential_allowed_role, admits boolean)
LANGUAGE plpgsql STABLE ROWS 16 SET search_path=pg_catalog,public AS $$
DECLARE chosen_ record; key_ public.authz_credential_role_key;
BEGIN
  IF p_agency IS NULL OR p_details IS NULL THEN
    RAISE EXCEPTION 'invalid role lookup mode' USING ERRCODE='22023'; END IF;
  IF COALESCE(cardinality(p_keys),0)=0 THEN RETURN; END IF;
  FOREACH key_ IN ARRAY p_keys LOOP
    IF NOT public.authz_actor_selector_valid(key_.actor_type) THEN
      RAISE EXCEPTION 'invalid role lookup actor selector' USING ERRCODE='22023'; END IF;
  END LOOP;
  FOR chosen_ IN
    -- Reuse one plan as the number of credentials in the lookup changes.
    WITH input AS MATERIALIZED (SELECT p_keys AS demands,p_agency AS agency,p_details AS details),
    requested AS (
      SELECT k::public.authz_credential_role_key AS demand,
        res.entity_type AS resource_type,parent.entity_type AS parent_type,
        a.authz_principal_roles AS principal_roles,i.agency OR a.credential_wildcard AS wildcard
      FROM input i CROSS JOIN LATERAL unnest(i.demands) k JOIN public.entity res ON res.id=k.resource
      JOIN public.entity parent ON parent.id=res.parent_id
      LEFT JOIN public.entity_type_config a ON a.entity_type=(k.actor_type).entity_type AND a.is_actor
      WHERE (k.actor_type).mode='any' OR a.entity_type IS NOT NULL
    ), keys AS MATERIALIZED (
      SELECT k.*,ROW(k.resource_type,scope.resource,(k.demand).role,selector.actor_type)::public.authz_credential_role_match AS lookup
      FROM requested k CROSS JOIN LATERAL (VALUES ((k.demand).resource),(NULL::uuid)) scope(resource)
      CROSS JOIN LATERAL (VALUES ((k.demand).actor_type,false),(ROW('any',NULL)::public.authz_actor_selector,true)) selector(actor_type,fallback)
      WHERE NOT selector.fallback OR k.wildcard AND ((k.demand).actor_type).mode='exact'
    ), scope AS (
      SELECT array_agg((lookup).resource_type) AS types,
        array_agg((lookup).role::public.authz_relation) AS roles,
        array_agg((lookup).resource) AS resources,array_agg(DISTINCT lookup) AS lookups
      FROM keys
    ), declarations AS MATERIALIZED (
      SELECT r AS policy,ROW(r.resource_type,r.resource_id,r.role,r.actor_type)::public.authz_credential_role_match AS lookup
      FROM public.credential_allowed_role r CROSS JOIN scope s
      WHERE r.resource_type=ANY(s.types) AND r.role::public.authz_relation=ANY(s.roles)
        AND (r.resource_id IS NULL OR r.resource_id=ANY(s.resources))
        AND ROW(r.resource_type,r.resource_id,r.role,r.actor_type)::public.authz_credential_role_match=ANY(s.lookups)
    ), matching AS MATERIALIZED (
      SELECT k.demand,d.policy,k.principal_roles,
        ((d.policy).parent_types IS NULL OR k.parent_type=ANY((d.policy).parent_types)) AS admits,
        2*((k.lookup).resource IS NOT NULL)::integer+((k.lookup).actor_type=(k.demand).actor_type)::integer AS precedence
      FROM keys k JOIN declarations d USING(lookup)
    ), markers AS (
      SELECT m.demand,unnest((m.policy).blocked_settings) AS marker FROM matching m WHERE (SELECT details FROM input)
    ), floors AS (
      SELECT m.demand,array_agg(DISTINCT m.marker ORDER BY m.marker) AS blocked_settings FROM markers m GROUP BY m.demand
    )
    SELECT DISTINCT ON (m.demand) m.demand,m.policy,m.admits,m.principal_roles,f.blocked_settings
    FROM matching m LEFT JOIN floors f USING(demand)
    -- Equal-ranked parent alternatives follow the declaration key order.
    ORDER BY m.demand,m.admits DESC,m.precedence DESC,(m.policy).parent_types
  LOOP
    demand:=chosen_.demand; policy:=chosen_.policy; admits:=chosen_.admits;
    IF p_details THEN
      policy.principal_roles:=COALESCE(policy.principal_roles,chosen_.principal_roles,'{}'::public.authz_relation[]);
      policy.blocked_settings:=COALESCE(chosen_.blocked_settings,'{}'::public.authz_content_marker[]);
    END IF;
    RETURN NEXT;
  END LOOP;
END $$;

-- The one role admission predicate, a role declared for the
-- resource and its parent type; any actor kind may hold it. The holders trigger checks each
-- insert with it, as the legacy import's final validation checked every credential it loaded.
CREATE FUNCTION public.credential_role_admitted(p_resource uuid,p_role public.authz_credential_role,p_actor_type public.authz_entity_type)
RETURNS boolean LANGUAGE sql STABLE SET search_path=pg_catalog,public AS $$
  SELECT CASE WHEN p_actor_type IS NULL THEN false ELSE EXISTS(
    SELECT FROM public.authz_credential_role_selection(ARRAY[ROW(p_resource,p_role,
      ROW('exact',p_actor_type)::public.authz_actor_selector)::public.authz_credential_role_key],false,false) k WHERE k.admits)
  END
$$;

-- Agency preserves its source-backed ungated wildcard eligibility. All winner,
-- inherited-principal and cumulative-floor work stays in the one selection body.



-- Structural new-holder placement only. The checked batch owns active target,
-- caller grants and the separately declared existing-holder support shortcut.
CREATE FUNCTION public.membership_direct_grant_placement_allowed(p_resource uuid,p_target uuid,
  p_mode public.authz_direct_grant_new_holder)
RETURNS boolean LANGUAGE sql STABLE SET search_path=pg_catalog,public AS $$
 SELECT EXISTS(SELECT FROM public.entity e JOIN public.entity parent ON parent.id=e.parent_id
   JOIN public.space s ON s.id=e.id JOIN public.entity actor ON actor.id=p_target
   WHERE e.id=p_resource AND CASE p_mode
    WHEN 'subspace_only' THEN parent.entity_type='space'::public.authz_entity_type
    WHEN 'same_account_at_root' THEN parent.entity_type='space'::public.authz_entity_type OR actor.parent_id=s.account_id
    ELSE false END)
$$;

-- authz-v0.1: nine typed policy relations replace the seven retired rule tables.
CREATE TABLE public.condition_group (
  id bigint PRIMARY KEY
);

CREATE TABLE public.predicate (
  id bigint PRIMARY KEY,
  group_id bigint NOT NULL REFERENCES public.condition_group(id) ON DELETE CASCADE,
  node public.authz_resource_mode NOT NULL CHECK (node<>'any'),
  resource uuid REFERENCES public.entity(id) ON DELETE RESTRICT,
  edge public.authz_edge_name,
  -- A predicate's test is a fact name (authz_fact_name) or the
  -- entity_type, entity_kind or answer test of the entity at its path (CAP-TYPE, CAP-PARENT-ANSWER).
  fact text NOT NULL CHECK (fact IN ('entity_type','entity_kind','answer')
    OR fact = ANY(enum_range(NULL::public.authz_fact_name)::text[])),
  "values" public.authz_scalar[] NOT NULL CHECK (public.authz_predicate_values_valid("values")),
  CHECK (CASE node
    WHEN 'self' THEN resource IS NULL AND edge IS NULL
    WHEN 'exact' THEN resource IS NOT NULL AND edge IS NULL
    WHEN 'edge' THEN resource IS NULL AND edge IS NOT NULL
    ELSE false END)
);
CREATE INDEX predicate_group ON public.predicate(group_id);
CREATE INDEX predicate_resource ON public.predicate(resource) WHERE resource IS NOT NULL;

-- An audience criterion names the audience its actor's type carries.
-- Each relation
-- of vocab-authz_edge_name.tsv is declared as ordered steps (parent, creator, reference, credential), so the evaluator
-- walks declared rows instead of per-relation code. Labels =
-- db/seed/rules-vocab/vocab-authz_path_{step_kind,direction,pick}.tsv; rows = rules/authz_path_step.tsv.
CREATE TYPE public.authz_path_step_kind AS ENUM ('parent','creator','reference','credential');
CREATE TYPE public.authz_path_direction AS ENUM ('forward','backward');
CREATE TYPE public.authz_path_pick AS ENUM ('each','nearest','topmost','terminal');

CREATE TABLE public.authz_path_step (
  relation public.authz_edge_name NOT NULL,
  variant smallint NOT NULL DEFAULT 1 CHECK (variant>0),
  ordinal smallint NOT NULL CHECK (ordinal>0),
  kind public.authz_path_step_kind NOT NULL,
  direction public.authz_path_direction NOT NULL DEFAULT 'forward',
  pick public.authz_path_pick NOT NULL DEFAULT 'each',
  repeat boolean NOT NULL DEFAULT false,
  include_origin boolean NOT NULL DEFAULT false,
  reference_role text,
  reference_namespace text GENERATED ALWAYS AS (
    CASE WHEN reference_role IS NOT NULL THEN 'entity_reference.role' END
  ) STORED,
  credential_role public.authz_credential_role,
  candidate_type public.authz_entity_type REFERENCES public.entity_type_config(entity_type),
  parent_type public.authz_entity_type REFERENCES public.entity_type_config(entity_type),
  origin_condition bigint REFERENCES public.condition_group(id) ON DELETE RESTRICT,
  while_condition bigint REFERENCES public.condition_group(id) ON DELETE RESTRICT,
  PRIMARY KEY (relation,variant,ordinal),
  FOREIGN KEY (reference_namespace,reference_role) REFERENCES public.attribute_type(namespace,name) MATCH FULL,
  CHECK (NOT repeat OR (kind='parent' AND direction='forward')),
  CHECK (NOT include_origin OR repeat),
  CHECK (pick='each' OR repeat),
  CHECK (kind<>'creator' OR direction='forward'),
  CHECK ((kind='reference')=(reference_role IS NOT NULL) AND (reference_role IS NULL OR btrim(reference_role)<>'') ),
  CHECK ((kind='credential')=(credential_role IS NOT NULL)),
  CHECK (kind<>'parent' OR direction<>'backward' OR candidate_type IS NOT NULL),
  CHECK (origin_condition IS NULL OR ordinal=1)
);
CREATE INDEX authz_path_step_origin_condition ON public.authz_path_step(origin_condition) WHERE origin_condition IS NOT NULL;
CREATE INDEX authz_path_step_while_condition ON public.authz_path_step(while_condition) WHERE while_condition IS NOT NULL;

CREATE TABLE public.criterion (
  id bigint PRIMARY KEY,
  subject_match public.authz_subject_match NOT NULL,
  relation public.authz_relation,
  audience public.authz_audience,
  mode public.authz_resource_mode, -- NULL only on an audience criterion
  resource uuid REFERENCES public.entity(id) ON DELETE RESTRICT,
  edge public.authz_edge_name,
  resource_type public.authz_entity_type,
  view public.authz_criterion_view NOT NULL,
  condition bigint REFERENCES public.condition_group(id) ON DELETE RESTRICT,
  CHECK ((subject_match='held' AND relation IS NOT NULL AND audience IS NULL)
    OR (subject_match='identity' AND relation IS NULL AND audience IS NULL AND view='direct')
    OR (subject_match='audience' AND relation IS NULL AND audience IS NOT NULL)),
  CHECK ((mode IS NULL) = (subject_match='audience')),
  CHECK (view='direct' OR mode<>'any'),
  CHECK (mode IS NULL OR CASE mode
    WHEN 'self' THEN resource IS NULL AND edge IS NULL
    WHEN 'exact' THEN resource IS NOT NULL AND edge IS NULL
    WHEN 'edge' THEN resource IS NULL AND edge IS NOT NULL
    WHEN 'any' THEN subject_match='identity' AND resource IS NULL AND edge IS NULL AND resource_type IS NOT NULL
    ELSE false END)
);
CREATE INDEX criterion_resource ON public.criterion(resource) WHERE resource IS NOT NULL;
CREATE INDEX criterion_condition ON public.criterion(condition) WHERE condition IS NOT NULL;

CREATE TABLE public.criterion_requirement (
  criterion bigint NOT NULL REFERENCES public.criterion(id) ON DELETE CASCADE,
  required bigint NOT NULL REFERENCES public.criterion(id) ON DELETE RESTRICT,
  PRIMARY KEY (criterion,required),
  CHECK (criterion<>required)
);
CREATE INDEX criterion_requirement_required ON public.criterion_requirement(required);

-- No stored alternatives; ancestor roles are read live through the
-- repeatable parent path.

CREATE TABLE public.grant_rule (
  id bigint PRIMARY KEY,
  target_type public.authz_entity_type,
  target_kind public.authz_entity_kind,
  target_id uuid REFERENCES public.entity(id) ON DELETE CASCADE,
  criterion bigint NOT NULL REFERENCES public.criterion(id) ON DELETE RESTRICT,
  privilege public.authz_privilege NOT NULL,
  cascade boolean NOT NULL,
  condition bigint REFERENCES public.condition_group(id) ON DELETE RESTRICT,
  CHECK (target_id IS NOT NULL OR target_type IS NOT NULL),
  CHECK (target_kind IS NULL OR target_type IS NOT NULL)
);
CREATE INDEX grant_rule_criterion ON public.grant_rule(criterion);
CREATE INDEX grant_rule_condition ON public.grant_rule(condition) WHERE condition IS NOT NULL;

CREATE TABLE public.inheritance (
  id bigint PRIMARY KEY,
  target_type public.authz_entity_type,
  target_kind public.authz_entity_kind,
  target_id uuid REFERENCES public.entity(id) ON DELETE CASCADE,
  edge public.authz_edge_name NOT NULL,
  excluded public.authz_privilege[] NOT NULL,
  condition bigint REFERENCES public.condition_group(id) ON DELETE RESTRICT,
  CHECK (CASE WHEN cardinality(excluded)=0 THEN true
    WHEN array_ndims(excluded)=1 THEN array_position(excluded,NULL) IS NULL
    ELSE false END),
  CHECK (target_id IS NOT NULL OR target_type IS NOT NULL),
  CHECK (target_kind IS NULL OR target_type IS NOT NULL)
);
CREATE INDEX inheritance_condition ON public.inheritance(condition) WHERE condition IS NOT NULL;

CREATE TABLE public.implication (
  id bigint PRIMARY KEY,
  target_type public.authz_entity_type,
  target_kind public.authz_entity_kind,
  target_id uuid REFERENCES public.entity(id) ON DELETE CASCADE,
  source public.authz_privilege NOT NULL,
  output public.authz_privilege NOT NULL,
  condition bigint REFERENCES public.condition_group(id) ON DELETE RESTRICT,
  CHECK (target_id IS NOT NULL OR target_type IS NOT NULL),
  CHECK (target_kind IS NULL OR target_type IS NOT NULL)
);
CREATE INDEX implication_condition ON public.implication(condition) WHERE condition IS NOT NULL;

CREATE TABLE public.eligibility_rule (
  id bigint PRIMARY KEY,
  subject_type public.authz_entity_type,
  subject_kind public.authz_entity_kind,
  target_type public.authz_entity_type NOT NULL,
  target_kind public.authz_entity_kind,
  criterion bigint NOT NULL REFERENCES public.criterion(id) ON DELETE RESTRICT,
  CHECK (subject_kind IS NULL OR subject_type IS NOT NULL)
);
CREATE INDEX eligibility_rule_criterion ON public.eligibility_rule(criterion);

CREATE INDEX grant_rule_selector ON public.grant_rule(target_type,target_kind,privilege,target_id);
CREATE INDEX grant_rule_instance ON public.grant_rule(target_id,privilege);
CREATE INDEX inheritance_selector ON public.inheritance(target_type,target_kind,target_id);
CREATE INDEX inheritance_instance ON public.inheritance(target_id);
CREATE INDEX implication_selector ON public.implication(target_type,target_kind,output,target_id);
CREATE INDEX implication_instance ON public.implication(target_id,output);
CREATE INDEX eligibility_rule_selector ON public.eligibility_rule(target_type,target_kind);
CREATE INDEX authz_principal_capable ON public.entity_type_config(principal_capable);

CREATE FUNCTION public.authz_requirement_write_isolation()
RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF current_setting('transaction_isolation')<>'read committed' THEN
    RAISE EXCEPTION 'authorization requirement writes require READ COMMITTED'
      USING ERRCODE='25000';
  END IF;
  RETURN NULL;
END $$;

CREATE TRIGGER requirement_write_isolation BEFORE INSERT OR UPDATE ON public.criterion_requirement
  FOR EACH STATEMENT EXECUTE FUNCTION public.authz_requirement_write_isolation();

CREATE FUNCTION public.authz_requirement_leaf_check()
RETURNS trigger LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  IF current_setting('transaction_isolation')<>'read committed' THEN
    RAISE EXCEPTION 'authorization requirement validation requires READ COMMITTED'
      USING ERRCODE='25000';
  END IF;
  -- An earlier deferred event may have been superseded within this transaction.
  IF NOT EXISTS (SELECT FROM public.criterion_requirement
    WHERE criterion=NEW.criterion AND required=NEW.required) THEN
    RETURN NULL;
  END IF;
  IF EXISTS (SELECT FROM public.criterion_requirement
    WHERE required=NEW.criterion OR criterion=NEW.required) THEN
    RAISE EXCEPTION 'authorization criterion requirements must reference leaves'
      USING ERRCODE='23514';
  END IF;
  RETURN NULL;
END $$;

CREATE CONSTRAINT TRIGGER requirement_leaf AFTER INSERT OR UPDATE ON public.criterion_requirement
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.authz_requirement_leaf_check();

-- ----------------------------------------------------------------------------
-- 7. MEMBERSHIP REQUESTS, SHARE LINKS
-- ----------------------------------------------------------------------------

-- application (inbound), invitation (outbound, to actor or email) or offer (bearer link), one lifecycle
-- The request's tree parent (entity.parent_id) is its resource (space, organization
-- or platform); no invitee names; the update time is entity.updated_at; an offer
-- is a bearer link with its token hash, expiry and use limit.
CREATE TABLE public.membership_request (
  id          uuid PRIMARY KEY,
  parent_request_id uuid REFERENCES membership_request(id) ON DELETE RESTRICT,
  CHECK (parent_request_id IS DISTINCT FROM id),
  kind        public.authz_entity_kind NOT NULL,
  actor_id    uuid REFERENCES entity(id) ON DELETE CASCADE,
  email       text CHECK (email = lower(email)),
  state       text,
  machine     public.authz_lifecycle_machine,
  CHECK ((machine IS NULL) = (state IS NULL)),
  profile_created boolean,
  invited_to_parent boolean,
  roles       public.authz_credential_role[] NOT NULL DEFAULT ARRAY['member'::public.authz_credential_role],
  withheld_roles jsonb NOT NULL DEFAULT '[]'::jsonb,
  token_hash  bytea UNIQUE CHECK (octet_length(token_hash)=32), -- SHA-256 of the presented offer token
  use_limit   integer,
  message     text,                                  -- welcome message (outbound)
  answers     jsonb,                                 -- [{question, value, sort_order}] (inbound); the request owns its answer files
  language    text,
  decided_by  uuid REFERENCES entity(id) ON DELETE SET NULL,
  decided_at  timestamptz,
  expires_at  timestamptz,
  CONSTRAINT membership_request_identity CHECK (actor_id IS NOT NULL OR email IS NOT NULL OR kind='membership_offer'),
  CONSTRAINT membership_request_progress CHECK (public.membership_request_progress_valid(kind,state,profile_created)),
  CONSTRAINT membership_request_parent_intent CHECK (
    (kind IN ('membership_application','membership_offer') AND invited_to_parent IS NULL) OR
    (kind IN ('membership_invitation','platform_invitation') AND invited_to_parent IS NOT NULL)),
  CONSTRAINT membership_request_offer_bearer CHECK (
    (kind='membership_offer') = (token_hash IS NOT NULL) AND (use_limit IS NULL OR kind='membership_offer')),
  entity_type public.authz_entity_type NOT NULL DEFAULT 'membership_request' CHECK (entity_type='membership_request'),
  FOREIGN KEY (id,entity_type) REFERENCES entity(id,entity_type) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
);


CREATE FUNCTION public.membership_role_usage(p_resource uuid,p_role public.authz_credential_role,
  p_actor_type public.authz_entity_type,p_count_scope public.authz_count_scope,
  p_count_pending boolean,p_exclude_actor uuid DEFAULT NULL,p_exclude_request uuid DEFAULT NULL)
RETURNS bigint LANGUAGE sql STABLE SET search_path=pg_catalog,public AS $$
  SELECT (
    SELECT count(DISTINCT c.actor_id) FROM public.credential c
    JOIN public.entity a ON a.id=c.actor_id
    WHERE c.resource_id=p_resource AND c.role::public.authz_relation=p_role::public.authz_relation
      AND c.actor_id IS DISTINCT FROM p_exclude_actor
      AND (p_count_scope='role'::public.authz_count_scope OR a.entity_type=p_actor_type)
  ) + (
    SELECT count(*) FROM public.membership_request r JOIN public.entity a ON a.id=r.actor_id
    JOIN public.entity re ON re.id=r.id -- the request's parent is its resource; its type keys the read to the requests
    WHERE p_count_pending AND re.entity_type='membership_request' AND re.parent_id=p_resource
      AND r.kind='membership_invitation'::public.authz_entity_kind AND r.state IN ('invited','accepting')
      AND p_role::public.authz_relation=ANY(r.roles::public.authz_relation[])
      AND r.id IS DISTINCT FROM p_exclude_request
      AND (p_exclude_actor IS NULL OR r.actor_id IS DISTINCT FROM p_exclude_actor)
      AND (p_count_scope='role'::public.authz_count_scope OR a.entity_type=p_actor_type)
  )
$$;
-- With the resource as the tree parent, the open-request key (resource, addressee, kind) spans entity and
-- membership_request; membership_request_identity_guard checks it (the former uq_membership_request_open).
CREATE INDEX idx_membership_request_actor ON public.membership_request(actor_id)
  WHERE ((kind='membership_application' AND state IN ('new','approving')) OR (kind='membership_invitation' AND state IN ('invited','accepting')));
CREATE INDEX idx_membership_request_email ON public.membership_request(email)
  WHERE ((kind='membership_application' AND state IN ('new','approving')) OR (kind='membership_invitation' AND state IN ('invited','accepting'))) AND email IS NOT NULL;
CREATE INDEX idx_open_platform_invitation_email ON public.membership_request(email)
  WHERE kind='platform_invitation' AND state='invited';
-- The offer sweep: an offer is due once cancelled or past its expiry, one key for both (#413).
CREATE INDEX idx_membership_offer_due ON public.membership_request
  ((CASE WHEN state='cancelled' THEN '-infinity'::timestamptz ELSE expires_at END)) WHERE kind='membership_offer';
CREATE INDEX idx_membership_request_parent ON public.membership_request(parent_request_id)
  WHERE parent_request_id IS NOT NULL;
-- The decider reference's ON DELETE SET NULL finds its rows by key (server-go#329).
CREATE INDEX idx_membership_request_decided_by ON public.membership_request(decided_by) WHERE decided_by IS NOT NULL;

-- share_link is dropped; a link is an offer (membership_request kind membership_offer).

-- ----------------------------------------------------------------------------
-- 8. TEMPLATES (authoring model)
-- ----------------------------------------------------------------------------

-- No apply_handler (code registered under the kind); no requires_stage (stage defaults are
-- stage_template_default rows).
CREATE TABLE template_kind (
  kind public.authz_entity_kind PRIMARY KEY,
  body_root_type public.authz_entity_type REFERENCES entity_type_config(entity_type),
  section_name text,
  choice_set_name text,
  picker_filter jsonb NOT NULL DEFAULT '{}',
  CHECK (num_nonnulls(body_root_type,section_name,choice_set_name)=1)
);
CREATE TABLE template (
  id uuid PRIMARY KEY,
  kind public.authz_entity_kind NOT NULL REFERENCES template_kind(kind),
  source_entity_id uuid REFERENCES entity(id) ON DELETE SET NULL,
  settings jsonb NOT NULL DEFAULT '{}' CHECK (jsonb_typeof(settings)='object'),
  captured_at timestamptz,
  updated_at timestamptz NOT NULL DEFAULT now(),
  entity_type public.authz_entity_type NOT NULL DEFAULT 'template' CHECK (entity_type='template'),
  FOREIGN KEY (id,entity_type) REFERENCES entity(id,entity_type) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED
);
CREATE TABLE template_slot (
  slot text PRIMARY KEY,
  owner_type public.authz_entity_type NOT NULL REFERENCES entity_type_config(entity_type),
  kind public.authz_entity_kind NOT NULL REFERENCES template_kind(kind),
  owner_root boolean NOT NULL DEFAULT false, -- restrict slot owner to its top-level type (L0 space)
  level integer CHECK (level >= 0),
  inherit_slot text REFERENCES template_slot(slot)
);
-- No stage_id; a stage's default template is a stage_template_default row.
CREATE TABLE template_default (
  owner_entity_id uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE,
  slot text NOT NULL REFERENCES template_slot(slot),
  template_id uuid REFERENCES template(id) ON DELETE NO ACTION -- NULL explicitly clears; no row means inherit
);
CREATE UNIQUE INDEX uq_template_default ON template_default(owner_entity_id, slot);
-- A row only while a stage has a default template.
CREATE TABLE stage_template_default (
  stage_id    uuid PRIMARY KEY REFERENCES choice(id) ON DELETE CASCADE,
  template_id uuid NOT NULL REFERENCES template(id) ON DELETE NO ACTION -- cleared explicitly with audit and notice, as template_default
);
-- template_seed is dropped; the bootstrap re-creates an emptied slot by its natural key.

-- ----------------------------------------------------------------------------
-- 9. LICENSING (config + assignments; entitlements resolved at read)
-- ----------------------------------------------------------------------------

CREATE TABLE license_plan (
  id               uuid PRIMARY KEY DEFAULT uuidv7(),
  name             text NOT NULL UNIQUE,
  scope            public.authz_entity_type NOT NULL CHECK (scope IN ('account','space')),
  tier             text,                             -- free|plus|premium|feature
  sort_order       integer NOT NULL DEFAULT 0,
  enabled          boolean NOT NULL DEFAULT true,
  requires_contact boolean NOT NULL DEFAULT false,
  auto_assign_to   public.authz_entity_type[] NOT NULL DEFAULT '{}'::public.authz_entity_type[],     -- {user,organization}: assignment-time owner-type match; account scope -> new account, space scope -> each new hosted L0 space; never a compute-time baseline
  pricing          jsonb                             -- {is_free, price_per_month, trial_enabled, requires_payment_method}
);
-- Scoped plan catalogue reads seek their plans before reading entitlements.
CREATE INDEX idx_license_plan_scope ON license_plan(scope);

CREATE TABLE plan_entitlement (
  plan_id     uuid NOT NULL REFERENCES license_plan(id) ON DELETE CASCADE,
  entitlement text NOT NULL,                         -- account-space-free, space-flag-office-documents, ...
  quantity    integer,                               -- NULL = boolean flag (any active grant); account quantities combine by MAX; space-scope rows always grant flags, never numeric space limits
  PRIMARY KEY (plan_id, entitlement)
);
-- Space creation starts from the entitlement flags for the requested kind. plan_id is included, not a key: as a key column
-- skip scan could serve plan_id lookups from this index instead of the primary key (server-go#62).
CREATE INDEX idx_plan_entitlement_flag ON plan_entitlement(entitlement) INCLUDE (plan_id);

CREATE TABLE plan_assignment (
  id               uuid PRIMARY KEY DEFAULT uuidv7(),
  plan_id          uuid NOT NULL REFERENCES license_plan(id) ON DELETE RESTRICT,
  target_entity_id uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE, -- account or space
  assigned_by      uuid REFERENCES entity(id) ON DELETE SET NULL,
  assigned_at      timestamptz NOT NULL DEFAULT now(),
  expires_at       timestamptz,
  external_ref     text                              -- billing system reference
);
CREATE INDEX idx_plan_assignment_target ON plan_assignment(target_entity_id);


CREATE OR REPLACE FUNCTION trg_account_plan_lock() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_TABLE_NAME='plan_assignment' THEN
    IF TG_OP<>'DELETE' AND NOT EXISTS(SELECT 1 FROM license_plan p JOIN entity e ON e.id=NEW.target_entity_id
      WHERE p.id=NEW.plan_id AND p.scope=e.entity_type) THEN
      RAISE EXCEPTION 'plan scope does not match assignment target' USING ERRCODE='AKL02';
    END IF;
  ELSIF TG_TABLE_NAME='license_plan' THEN
    IF NEW.scope IS DISTINCT FROM OLD.scope AND EXISTS(SELECT 1 FROM plan_assignment a JOIN entity e ON e.id=a.target_entity_id
      WHERE a.plan_id=OLD.id AND e.entity_type<>NEW.scope) THEN
      RAISE EXCEPTION 'plan scope does not match existing assignments' USING ERRCODE='AKL02';
    END IF;
  END IF;
  IF TG_OP='DELETE' THEN RETURN OLD; END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER assignment_plan_lock BEFORE INSERT OR UPDATE OR DELETE ON plan_assignment FOR EACH ROW EXECUTE FUNCTION trg_account_plan_lock();
CREATE TRIGGER license_plan_lock BEFORE UPDATE ON license_plan FOR EACH ROW EXECUTE FUNCTION trg_account_plan_lock();


-- p_assigned_by records who assigns (the core service actor for bootstrap rows).
CREATE OR REPLACE FUNCTION assign_account_base_plans(p_account uuid,p_assigned_by uuid DEFAULT NULL) RETURNS void LANGUAGE plpgsql AS $$
DECLARE owner_type public.authz_entity_type; selected uuid[];
BEGIN
  SELECT owner.entity_type INTO owner_type FROM account a JOIN entity e ON e.id=a.id
    JOIN entity owner ON owner.id=e.parent_id WHERE a.id=p_account;
  IF NOT FOUND THEN RAISE EXCEPTION 'base plan requires an account owner' USING ERRCODE='AKL01'; END IF;
  SELECT array_agg(id ORDER BY id) INTO selected FROM (
    SELECT id FROM license_plan WHERE scope='account' AND enabled AND owner_type=ANY(auto_assign_to)
    ORDER BY id) p;
  IF COALESCE(cardinality(selected),0)=0 THEN
    RAISE EXCEPTION 'no base account plan configured for owner type %',owner_type USING ERRCODE='AKL01';
  END IF;
  INSERT INTO plan_assignment(plan_id,target_entity_id,assigned_by)
    SELECT p.id,p_account,p_assigned_by FROM unnest(selected) p(id) WHERE NOT EXISTS(
      SELECT 1 FROM plan_assignment a WHERE a.plan_id=p.id AND a.target_entity_id=p_account AND a.expires_at IS NULL);
END $$;


-- ----------------------------------------------------------------------------
-- 10. ACTIVITY, NOTIFICATION, OUTBOX, AUDIT, PUSH
-- ----------------------------------------------------------------------------

-- append-only event substrate; all feeds computed at read. One table read through its time-ordered indexes,
-- kept with no retention: activity history is kept for good. payload
-- freezes typed actor_facts; missing actor facts render an erased placeholder.
CREATE TABLE activity (
  row_id       bigint GENERATED ALWAYS AS IDENTITY,
  id           uuid NOT NULL DEFAULT uuidv7(),
  type         text NOT NULL,
  actor_id     uuid NOT NULL REFERENCES entity(id),   -- effective actor
  subject_id   uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE,
  scope_id     uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE, -- containing space at write time
  root_id      uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE, -- L0 space at write time
  payload      jsonb NOT NULL DEFAULT '{}',
  visibility   boolean NOT NULL DEFAULT true,
  created_at   timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (created_at, row_id),
  UNIQUE (id, created_at)  -- the primary key is the only key led by time, and a keyed read binds both its columns
);
CREATE INDEX idx_activity_actor_refs ON activity USING gin ((payload #> '{refs,actors}') jsonb_path_ops);
CREATE INDEX idx_activity_scope ON activity(scope_id, row_id DESC);
-- The scoped feed and its count read keys only; the page rows alone visit the table
CREATE INDEX idx_activity_scope_time ON activity(scope_id, created_at DESC, row_id DESC) INCLUDE (type, actor_id, subject_id) WHERE visibility;
-- A feed over several spaces reads its one-month windows and its page rows by month, its spaces' keys together (#448)
CREATE INDEX idx_activity_month ON activity((date_trunc('month',created_at AT TIME ZONE 'UTC')), scope_id, created_at DESC, row_id DESC)
  INCLUDE (type, actor_id, subject_id) WHERE visibility;
CREATE INDEX idx_activity_actor ON activity(actor_id, row_id DESC);
CREATE INDEX idx_activity_subject ON activity(subject_id, row_id DESC);
CREATE INDEX idx_activity_root ON activity(root_id, row_id DESC);

-- INBOX PROJECTION: one row per recipient per notification, written ASYNCHRONOUSLY by the outbox consumer
-- (recipient/preference timing declared per kind), never inline with the mutation. Content rebuildable only from retained
-- facts and recipient evidence; per-row read/archived marks are user facts. Retained ~90 days.
-- Store is an adapter: can move to Redis/Scylla when measured; the write path does not change.
-- Every row is DETERMINISTIC: uuid_v5(recipient_id, outbox_id || ':' || type), created_at = event time.
-- Purpose is part of identity: an admin sender receives both the admin item and the sender confirmation.
CREATE TABLE notification (
  id              uuid NOT NULL,                     -- uuid_v5(recipient_id, outbox_id || ':' || type)
  recipient_id    uuid NOT NULL,                     -- soft ref (actor); no FK across partitions
  outbox_id       bigint NOT NULL,                   -- the event that produced this row (idempotency key with created_at + recipient)
  payload         jsonb NOT NULL DEFAULT '{}',       -- frozen at event time (names, titles)
  type_id         uuid NOT NULL,
  type_kind       public.attribute_kind NOT NULL DEFAULT 'notification' CHECK (type_kind = 'notification'),
  activity_row_id bigint,                            -- soft ref to the source event
  state           text NOT NULL DEFAULT 'unread' CHECK (state IN ('unread','read','archived')),
  created_at      timestamptz NOT NULL DEFAULT now(),
  read_at         timestamptz,
  PRIMARY KEY (created_at, id),
  UNIQUE (created_at, recipient_id, outbox_id, type_id),
  FOREIGN KEY (type_kind, type_id) REFERENCES attribute_type(kind, id)
) PARTITION BY RANGE (created_at);
CREATE INDEX idx_notification_actor_refs ON notification USING gin ((payload #> '{refs,actors}') jsonb_path_ops);
CREATE INDEX idx_notification_inbox ON notification(recipient_id, type_id, created_at DESC);
CREATE INDEX idx_notification_retained ON notification(recipient_id, created_at DESC, id DESC);
CREATE INDEX idx_notification_unread ON notification(recipient_id, type_id) WHERE state = 'unread';
CREATE TABLE notification_default PARTITION OF notification DEFAULT;   -- monthly partitions: ensure_partitions('notification', 3) at startup and by the sweeper; a non-empty default partition is an alert

-- The relay marks the source outbox row published. The intake worker uses that row
-- to write inbox and delivery rows and mark intake complete in one transaction. Delivery rows have their own retention.

CREATE TABLE notification_delivery (
  outbox_id bigint NOT NULL CHECK (outbox_id > 0),
  purpose text NOT NULL,
  recipient_id uuid,                         -- pseudonymous identity retained after erasure; never an address
  destination_selector text NOT NULL CHECK (destination_selector IN ('actor','platform_support','invitation')),
  destination_key text GENERATED ALWAYS AS (COALESCE(recipient_id::text,destination_selector)) STORED,
  channel text NOT NULL CHECK (channel IN ('inapp','email','push')),
  destination jsonb,                         -- private resolved address/device data; erased together with rendered content
  payload jsonb,                             -- rendered copy + typed refs/actor_facts; NULL after suppression
  state text NOT NULL DEFAULT 'sending',
  attempts smallint NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 5),
  outcome text,
  created_at timestamptz NOT NULL DEFAULT statement_timestamp(),
  updated_at timestamptz NOT NULL DEFAULT statement_timestamp(),
  PRIMARY KEY (outbox_id,purpose,destination_key,channel),
  CHECK ((destination_selector='actor') = (recipient_id IS NOT NULL)),
  CHECK (destination_selector='actor' OR channel='email'),
  CHECK (state<>'suppressed' OR (destination IS NULL AND payload IS NULL)),
  -- Delivery can expire before its first provider attempt.
  CHECK (state NOT IN ('sent','sent_unknown') OR attempts>0),
  -- An e-mail is exhausted by its five claims; a push by its endpoints' calls, on any claim (public server-go #450).
  CHECK (outcome IS DISTINCT FROM 'exhausted' OR attempts=5 OR channel='push'),
  -- A push given up with an unknown answer stays apart from one that definitely failed (outcome_unknown, #450).
  CHECK (state<>'dead_letter' OR COALESCE(outcome IN ('expired','exhausted','outcome_unknown'),false)),
  machine public.authz_lifecycle_machine NOT NULL DEFAULT 'notification_delivery' CHECK (machine='notification_delivery')
);
CREATE INDEX idx_notification_delivery_actors ON notification_delivery USING gin ((payload #> '{refs,actors}') jsonb_path_ops);
CREATE INDEX idx_notification_delivery_recipient ON notification_delivery(recipient_id);
CREATE INDEX idx_notification_delivery_pending ON notification_delivery(state,updated_at) WHERE state IN ('sending','sent_unknown');
CREATE INDEX idx_notification_delivery_done ON notification_delivery(state, updated_at)
  WHERE state='dead_letter' OR (state='sent' AND channel='push'); -- retention sweep (#413)
CREATE INDEX idx_notification_delivery_finished ON notification_delivery(created_at)
  WHERE state='suppressed' OR (state='sent' AND channel<>'push'); -- retention sweep (#413)

-- notification_debounce is dropped; its state is the recipient's actor_state core.notification_debounce.

-- A user's channel choice per notification purpose, only where it differs
-- from the purpose's declared defaults; an absent row is the default.
CREATE TABLE notification_preference (
  user_id    uuid NOT NULL REFERENCES "user"(id) ON DELETE CASCADE,
  purpose_id uuid NOT NULL REFERENCES attribute_type(id) ON DELETE CASCADE,
  in_app     boolean NOT NULL,
  email      boolean NOT NULL,
  push       boolean NOT NULL,
  PRIMARY KEY (user_id, purpose_id)
);
CREATE INDEX idx_notification_preference_purpose ON notification_preference(purpose_id);

-- Native messaging. Sync snapshot token.
CREATE TABLE message (
  id uuid PRIMARY KEY DEFAULT uuidv7(),
  -- The scope is a room for room events and the recipient actor for contact.
  scope_id uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE,
  tx xid8 NOT NULL DEFAULT pg_current_xact_id(),
  origin_server_ts bigint NOT NULL CHECK(origin_server_ts BETWEEN 1 AND 9007199254740991),
  kind public.attribute_kind NOT NULL DEFAULT 'message' CHECK(kind='message'),
  kind_id uuid NOT NULL,
  sender_id uuid REFERENCES entity(id),
  owner_actor_id uuid,
  state_key text,
  relation_id uuid,
  relation_kind text,
  reply_root_id uuid REFERENCES message(id),
  media_file_id uuid REFERENCES file(id) ON DELETE RESTRICT,
  media_locator_id uuid REFERENCES link(id) ON DELETE RESTRICT,
  payload jsonb NOT NULL CHECK(jsonb_typeof(payload)='object'),
  dedupe_key bytea UNIQUE CHECK(dedupe_key IS NULL OR octet_length(dedupe_key)=32),
  request_hash bytea CHECK(request_hash IS NULL OR octet_length(request_hash)=32),
  created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  -- The client's transaction ID of a Matrix write. Only the device whose retry key (dedupe_key) it reproduces is told it.
  transaction_id text,
  CHECK(dedupe_key IS NULL OR request_hash IS NOT NULL),
  CHECK((relation_id IS NULL)=(relation_kind IS NULL)),
  CHECK((media_file_id IS NULL)=(media_locator_id IS NULL)),
  CHECK(relation_id IS DISTINCT FROM id AND reply_root_id IS DISTINCT FROM id),
  UNIQUE(scope_id,origin_server_ts),
  UNIQUE(scope_id,id), -- a reply binding's root must belong to its room.
  FOREIGN KEY(kind,kind_id) REFERENCES attribute_type(kind,id),
  FOREIGN KEY(scope_id,relation_id) REFERENCES message(scope_id,id)
);

-- Typed reply-chain identity; no polymorphic UUID or synthetic root entity.
CREATE TABLE room_agent_reply (
  room_id uuid NOT NULL REFERENCES room(id) ON DELETE CASCADE,
  reply_root_id uuid NOT NULL,
  agent_id uuid NOT NULL REFERENCES agent(id) ON DELETE CASCADE,
  external_ref text,
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY(room_id,reply_root_id),
  FOREIGN KEY(room_id,reply_root_id) REFERENCES message(scope_id,id)
);
CREATE INDEX idx_message_media_file ON message(media_file_id) WHERE media_file_id IS NOT NULL;
CREATE INDEX idx_message_media_locator ON message(media_locator_id) WHERE media_locator_id IS NOT NULL;
-- Retire only media-bearing messages of the selected scopes.
CREATE INDEX idx_message_media_scope ON message(scope_id) WHERE media_locator_id IS NOT NULL;
-- Sync snapshot token: read an individual room or owner scope by writer transaction.
CREATE INDEX idx_message_scope_tx ON message(scope_id,tx);
CREATE INDEX idx_message_room_state ON message(scope_id,kind_id,state_key,origin_server_ts DESC)
  WHERE owner_actor_id IS NULL AND state_key IS NOT NULL;
-- A ban names its actor after the role is gone: a write that changes the actor's face marks the rooms that ban them (#22).
CREATE INDEX idx_message_member_ban ON message(state_key,kind_id) WHERE owner_actor_id IS NULL AND payload->>'membership'='ban';
-- A message's newest edit, reactions and redactions are read by (relation, kind), newest first.
CREATE INDEX idx_message_relation ON message(relation_id,relation_kind,origin_server_ts) WHERE relation_id IS NOT NULL;
CREATE INDEX idx_message_root ON message(reply_root_id,origin_server_ts) WHERE reply_root_id IS NOT NULL;
CREATE INDEX idx_message_sender ON message(sender_id) WHERE sender_id IS NOT NULL;

-- A Matrix read marker or receipt (#404): one row per room, reader, kind and category, moved forward in place by
-- WriteMatrixReadMarker. A receipt is public; a private_receipt and the fully_read marker reach only their reader.
-- The category is unthreaded, main or root:<thread root id> (fully_read is unthreaded). target_ts is the target's
-- origin_server_ts: a move goes only to a newer target, and unread counts compare it without reading the target.
-- tx is set again on every move, so a sync position sees the move. A conversation reset keeps them, with the messages
-- they point at.
CREATE TABLE read_marker (
  room_id uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE,
  reader_id uuid NOT NULL,
  kind text NOT NULL CHECK(kind IN ('receipt','private_receipt','fully_read')),
  category text NOT NULL,
  target_id uuid NOT NULL,
  target_ts bigint NOT NULL,
  read_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  tx xid8 NOT NULL DEFAULT pg_current_xact_id(),
  PRIMARY KEY(room_id,reader_id,kind,category)
);
-- A sync position reads the room's markers moved after it.
CREATE INDEX idx_read_marker_room_tx ON read_marker(room_id,tx);
CREATE INDEX idx_message_actor_refs ON message USING gin ((payload#>'{refs,actors}') jsonb_path_ops);


CREATE TABLE push_subscription (
  id         uuid PRIMARY KEY DEFAULT uuidv7(),
  user_id    uuid NOT NULL REFERENCES entity(id) ON DELETE RESTRICT,
  transport_id uuid NOT NULL REFERENCES attribute_type(id), -- explicit declared transport, no default
  endpoint   text NOT NULL UNIQUE,
  keys       jsonb,                                  -- {p256dh, auth} for Web Push; NULL for native tokens
  user_agent text,
  status     text NOT NULL DEFAULT 'active' CHECK (status IN ('active','disabled','expired')),
  last_active_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  app        text,                                   -- configured push app id (push_apps); NULL = the deployment default (#264)
  device_id  text,                                   -- Matrix device of a device-bound registration; deleted with its grant (#270)
  binding    uuid NOT NULL DEFAULT uuidv7()          -- new at each registration: push progress and feedback name it (#450)
);
CREATE INDEX idx_push_subscription_user ON push_subscription(user_id);
CREATE INDEX idx_push_subscription_status ON push_subscription(transport_id, status, last_active_at); -- retention sweep (#413)
CREATE INDEX idx_push_subscription_pusher ON push_subscription(app, (keys->>'pushkey')) WHERE keys ? 'pushkey'; -- a Matrix pusher's app id and pushkey (#375)

-- Transactional outbox → JetStream: subject alkemio.<kind>.<aggregate_id>, Nats-Msg-Id = id:redelivery.
CREATE TABLE outbox (
  id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  kind         text NOT NULL,
  aggregate_id uuid NOT NULL,                        -- platform id for global events
  correlation_id uuid,                              -- private request trace, absent for background work
  trace_parent text CHECK (trace_parent ~ '^00-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}$'), -- W3C traceparent of the producing span, absent for background work
  payload      jsonb NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now(),
  redelivery   smallint NOT NULL DEFAULT 0 CHECK (redelivery >= 0), -- transport retry generation, never a projection fence
  published_at timestamptz,
  notification_intake_complete boolean NOT NULL DEFAULT false
);
CREATE INDEX idx_outbox_actor_refs ON outbox USING gin ((payload #> '{refs,actors}') jsonb_path_ops);
CREATE INDEX idx_outbox_pending ON outbox(id) WHERE published_at IS NULL;
CREATE INDEX idx_outbox_published ON outbox(kind, published_at) WHERE published_at IS NOT NULL; -- retention sweep (#413)
-- Find the immediate delivery decision by the unread message key.
CREATE INDEX idx_outbox_chat_message ON outbox ((payload->>'message_id')) WHERE kind='chat.message.changed.v1';

-- Kept forever, no retention; no age-based sweeper deletion.
CREATE TABLE audit_entry (
  recorded_tx        xid8 NOT NULL DEFAULT pg_current_xact_id(),
  id                 uuid PRIMARY KEY DEFAULT uuidv7(),
  category           text NOT NULL,                  -- identity|email_change|account_delete|platform_operations|license
  action             text NOT NULL,
  initiator_id       uuid REFERENCES entity(id) ON DELETE SET NULL,
  initiator_role     text,                           -- self|platform role name|system|service
  effective_actor_id uuid REFERENCES entity(id) ON DELETE SET NULL,
  subject_id         uuid,
  correlation_id     uuid,
  outcome            text,
  payload            jsonb NOT NULL DEFAULT '{}',
  created_at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_audit_subject ON audit_entry(subject_id, category, created_at DESC);
ALTER TABLE audit_entry ADD CONSTRAINT ck_email_change_completion_identity CHECK (
 NOT (category='email_change' AND action='email_change' AND outcome='completed') OR (correlation_id IS NOT NULL AND subject_id IS NOT NULL));
CREATE UNIQUE INDEX uq_email_change_completed ON audit_entry(correlation_id)
  WHERE category='email_change' AND action='email_change' AND outcome='completed';

-- ----------------------------------------------------------------------------
-- 10a. ATTESTATIONS (EU trust model: QES/PAdES signatures, SD-JWT VC / mdoc credentials; chains)
--      Executed by legacy's trust gateway, imported into cmd/file as is (Cleverbase Go SDK), which core calls synchronously in the
--      cluster with no outbox command; rows written back here.
-- ----------------------------------------------------------------------------
CREATE TABLE attestation (
  admitted_tx xid8,
  id                    uuid PRIMARY KEY DEFAULT uuidv7(),
  kind_id               uuid NOT NULL REFERENCES attribute_type(id),          -- registry row (kind='attestation'): subject types, issuer policy, claim schema/DCQL, grants
  subject_entity_id     uuid NOT NULL REFERENCES entity(id) ON DELETE CASCADE, -- document | post | template | space | organization | user | agent | ...
  subject_hash          bytea,                                                 -- exactly what was attested (file sha256, blueprint hash, model-card hash)
  issuer_actor_id       uuid REFERENCES entity(id) ON DELETE SET NULL,         -- platform / user / org signing here
  issuer_external       jsonb,                                                 -- external issuer identity (x5c chain subject, DID, trust-list entry) for wallet-presented credentials
  format                text NOT NULL CHECK (format IN ('pades','cades','sd_jwt_vc','mdoc','jws')),
  payload_file_id       uuid REFERENCES file(id) ON DELETE RESTRICT,           -- signed PDF / container
  payload               bytea,                                                 -- compact credential / signature when small
  claims                jsonb NOT NULL DEFAULT '{}',                           -- disclosed attributes
  status                text NOT NULL DEFAULT 'valid',                          -- lifecycle_state kind 'attestation'; leaving 'valid' drops credentials granted_via this row
  status_ref            text,                                                  -- status-list URI + index
  verification          jsonb,                                                 -- SDK verification record (chain, trust anchor, timestamp, qualified gate)
  parent_attestation_id uuid REFERENCES attestation(id) ON DELETE SET NULL,    -- chains: endorsement, re-issuance, provenance
  issued_at             timestamptz NOT NULL DEFAULT now(),
  expires_at            timestamptz,
  verified_at           timestamptz,
  revoked_at            timestamptz,
  session               jsonb,                                                 -- a pending signing attempt: its deadline, then the trust gateway's session with the SDK handle sealed; cleared by the transaction that ends the attempt
  machine public.authz_lifecycle_machine NOT NULL DEFAULT 'attestation' CHECK (machine='attestation')
);
CREATE INDEX idx_attestation_subject ON attestation(subject_entity_id, kind_id, status);
-- a document's signed copies: the valid attestations of the read subjects only (the signing-reads bench)
CREATE INDEX idx_attestation_valid_subject ON attestation(subject_entity_id) WHERE status = 'valid';
CREATE INDEX idx_attestation_issuer ON attestation(issuer_actor_id);
CREATE INDEX idx_attestation_chain ON attestation(parent_attestation_id);
-- deleteFile's carried check and the payload's ON DELETE RESTRICT probe
CREATE INDEX idx_attestation_payload_file ON attestation(payload_file_id) WHERE payload_file_id IS NOT NULL;
CREATE INDEX idx_attestation_expiry ON attestation(expires_at) WHERE status = 'valid' AND expires_at IS NOT NULL;
-- the gateway's session store reads a journey by its correlation id, and the provider callback by its one-shot OAuth state
CREATE UNIQUE INDEX uq_attestation_session_correlation ON attestation ((session->>'correlationId')) WHERE session IS NOT NULL;
CREATE UNIQUE INDEX uq_attestation_session_state ON attestation ((session->'gateway'->>'OAuthState')) WHERE session->'gateway'->>'OAuthState' <> '';

-- ----------------------------------------------------------------------------
-- 10b. LIFECYCLES AS DATA (replaces per-entity XState machines)
-- ----------------------------------------------------------------------------
-- the states of every lifecycle'd column (replaces CHECK lists): a new state = a row; `initial` = insertable; `principal` = an actor in
-- this state still acts as itself (false → no self authority; anonymous fallback only where the kind permits it)
CREATE TABLE lifecycle_state (
  kind      public.authz_lifecycle_machine NOT NULL,                            -- membership_request:application | membership_request:invitation | organization:verification | organization:status | user | post | space | agent | ai_invocation | attestation
  state     text NOT NULL,
  initial   boolean NOT NULL DEFAULT false,
  principal boolean NOT NULL DEFAULT true,
  effect public.authz_lifecycle_effect,
  CONSTRAINT lifecycle_effect_shape CHECK (
    effect IS NOT DISTINCT FROM NULL::public.authz_lifecycle_effect
    OR ((effect).handler IS NOT NULL AND btrim((effect).handler)<>''
      AND (effect).completion_event IS NOT NULL AND btrim((effect).completion_event)<>'')),
  PRIMARY KEY (kind, state)
);

CREATE TABLE lifecycle_transition (
  kind       public.authz_lifecycle_machine NOT NULL,
  from_state text NOT NULL,
  event      text NOT NULL,
  to_state   text NOT NULL,
  privilege  public.authz_privilege,                                    -- privilege required on the resource to fire the event (verdict-checked in the app);
                                                      -- NULL = anyone who can READ the resource; 'SELF' = the actor is the row's subject (on_behalf_of / invited actor)
  PRIMARY KEY (kind, from_state, event),
  FOREIGN KEY (kind, from_state) REFERENCES lifecycle_state(kind, state),
  FOREIGN KEY (kind, to_state)   REFERENCES lifecycle_state(kind, state),
  control public.authz_lifecycle_control NOT NULL,
  CONSTRAINT lifecycle_admission_shape CHECK (
    (control IN ('read','self','system') AND privilege IS NULL)
    OR (control='privilege' AND privilege IS NOT NULL))
);

ALTER TABLE organization ADD FOREIGN KEY (verification_machine,verification_state) REFERENCES lifecycle_state(kind,state);
ALTER TABLE organization ADD FOREIGN KEY (status_machine,status) REFERENCES lifecycle_state(kind,state);
ALTER TABLE identity_binding ADD FOREIGN KEY (machine,state) REFERENCES lifecycle_state(kind,state);
ALTER TABLE "user" ADD FOREIGN KEY (machine,status) REFERENCES lifecycle_state(kind,state);
ALTER TABLE parked_actor ADD FOREIGN KEY (machine,status) REFERENCES lifecycle_state(kind,state);
ALTER TABLE agent ADD FOREIGN KEY (machine,status) REFERENCES lifecycle_state(kind,state);
ALTER TABLE ai_invocation ADD FOREIGN KEY (machine,status) REFERENCES lifecycle_state(kind,state);
ALTER TABLE attestation ADD FOREIGN KEY (machine,status) REFERENCES lifecycle_state(kind,state);
ALTER TABLE notification_delivery ADD FOREIGN KEY (machine,state) REFERENCES lifecycle_state(kind,state);
ALTER TABLE public.membership_request ADD FOREIGN KEY (machine,state) REFERENCES lifecycle_state(kind,state);
ALTER TABLE entity_fact ADD FOREIGN KEY (machine,state) REFERENCES lifecycle_state(kind,state);

-- Existing lifecycle triggers enforce transitions. Foreign keys admit the declared states.
CREATE OR REPLACE FUNCTION trg_lifecycle() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE machine_ public.authz_lifecycle_machine; oldv text; newv text;
BEGIN
  IF TG_ARGV[0]='fact' THEN
    machine_ := NEW.machine;
    IF machine_ IS NULL THEN
      IF EXISTS(SELECT FROM public.attribute_type a WHERE a.authz_fact_name=NEW.fact_id AND a.authz_fact_domain IS NOT NULL
          AND NOT EXISTS(SELECT FROM unnest(a.authz_fact_domain) d WHERE d IS NOT DISTINCT FROM NEW.value)) THEN
        RAISE EXCEPTION 'fact % value is outside its declared domain',NEW.fact_id USING ERRCODE='23514'; END IF;
      RETURN NEW;
    END IF;
    IF TG_OP='INSERT' THEN RETURN NEW; END IF;
    oldv := OLD.state;
    newv := NEW.state;
  ELSE
    IF TG_OP='INSERT' THEN RETURN NEW; END IF;
    IF TG_ARGV[0]='row' THEN machine_ := NEW.machine;
    ELSE machine_ := TG_ARGV[0]::public.authz_lifecycle_machine; END IF;
    EXECUTE format('SELECT ($1).%I::text, ($2).%I::text',TG_ARGV[1],TG_ARGV[1]) INTO oldv,newv USING OLD,NEW;
  END IF;
  IF oldv IS DISTINCT FROM newv AND machine_ IS NOT NULL AND NOT EXISTS(
    SELECT FROM public.lifecycle_transition t WHERE t.kind=machine_ AND t.from_state=oldv AND t.to_state=newv) THEN
    RAISE EXCEPTION 'no transition % → % for %',oldv,newv,machine_ USING ERRCODE='AKT01'; END IF;
  RETURN NEW;
END $$;
-- Post and space status are entity_fact rows; template_seed is dropped.
CREATE TRIGGER entity_fact_lifecycle AFTER INSERT OR UPDATE OF value ON entity_fact
 FOR EACH ROW EXECUTE FUNCTION trg_lifecycle('fact','value');
CREATE TRIGGER membership_request_lifecycle AFTER INSERT OR UPDATE ON public.membership_request
 FOR EACH ROW EXECUTE FUNCTION public.trg_lifecycle('row','state');
CREATE TRIGGER organization_lifecycle AFTER INSERT OR UPDATE OF verification_state ON organization FOR EACH ROW EXECUTE FUNCTION trg_lifecycle('organization:verification','verification_state');
CREATE TRIGGER organization_status_lifecycle AFTER INSERT OR UPDATE OF status ON organization FOR EACH ROW EXECUTE FUNCTION trg_lifecycle('organization:status','status');
CREATE TRIGGER identity_binding_lifecycle AFTER INSERT OR UPDATE OF state ON identity_binding FOR EACH ROW EXECUTE FUNCTION trg_lifecycle('identity_binding','state');
CREATE TRIGGER user_lifecycle AFTER INSERT OR UPDATE OF status ON "user" FOR EACH ROW EXECUTE FUNCTION trg_lifecycle('user','status');
CREATE TRIGGER parked_actor_lifecycle AFTER INSERT OR UPDATE OF status ON parked_actor FOR EACH ROW EXECUTE FUNCTION trg_lifecycle('parked_actor','status');
CREATE TRIGGER agent_lifecycle AFTER INSERT OR UPDATE OF status ON agent FOR EACH ROW EXECUTE FUNCTION trg_lifecycle('agent','status');
CREATE TRIGGER ai_invocation_lifecycle AFTER INSERT OR UPDATE OF status ON ai_invocation FOR EACH ROW EXECUTE FUNCTION trg_lifecycle('ai_invocation','status');
CREATE TRIGGER attestation_lifecycle AFTER INSERT OR UPDATE OF status ON attestation FOR EACH ROW EXECUTE FUNCTION trg_lifecycle('attestation','status');

-- ----------------------------------------------------------------------------
-- 11. GUARDS AND HELPERS (verdict functions carried from 0001)
-- ----------------------------------------------------------------------------

-- Subtree and ancestor reads follow indexed edges and stop at the self-parent.
CREATE OR REPLACE FUNCTION entity_ancestors(p_id uuid) RETURNS TABLE(id uuid, entity_type public.authz_entity_type, depth integer) LANGUAGE sql STABLE ROWS 8 AS $$
  WITH RECURSIVE up AS (
    SELECT e.id, e.parent_id, e.entity_type, 0 AS depth FROM entity e WHERE e.id = p_id
    UNION ALL
    SELECT e.id, e.parent_id, e.entity_type, up.depth + 1 FROM up CROSS JOIN LATERAL (
     SELECT id,parent_id,entity_type FROM entity WHERE id=up.parent_id AND up.parent_id<>up.id OFFSET 0) e
  ) SELECT id, entity_type, depth FROM up;
$$;

CREATE OR REPLACE FUNCTION entity_subtree(p_id uuid) RETURNS TABLE(id uuid, entity_type public.authz_entity_type, depth integer) LANGUAGE sql STABLE AS $$
  WITH RECURSIVE down AS (
    SELECT e.id, e.entity_type, 0 AS depth FROM entity e WHERE e.id = p_id
    UNION ALL SELECT e.id, e.entity_type, down.depth + 1 FROM down
    CROSS JOIN LATERAL (SELECT id,entity_type FROM entity WHERE parent_id=down.id AND id<>parent_id OFFSET 0) e
  ) SELECT id, entity_type, depth FROM down;
$$;

-- nearest containing space (feeds, search scope, activity.scope_id)
CREATE OR REPLACE FUNCTION entity_space(p_id uuid) RETURNS uuid LANGUAGE sql STABLE AS $$
  SELECT a.id FROM entity_ancestors(p_id) a WHERE a.entity_type = 'space' ORDER BY a.depth LIMIT 1;
$$;

-- Canonical space entitlement source for reads and mutation-time introduction checks.
-- Only the hosted root's active space plans participate; space entitlements are flags, always NULL quantity.
CREATE FUNCTION space_entitlements(p_space uuid) RETURNS TABLE(entitlement text, quantity integer)
LANGUAGE sql STABLE AS $$
  -- the root is the one ancestor space carrying account_id (AKS01); its plans are read by its key
  WITH active_plans AS MATERIALIZED (
    SELECT array_agg(lp.id) FILTER (WHERE lp.scope='space' AND lp.enabled) AS ids
    FROM license_plan lp WHERE lp.id=ANY(ARRAY(
      SELECT pa.plan_id FROM plan_assignment pa WHERE pa.target_entity_id=(
        SELECT root.id FROM space requested CROSS JOIN LATERAL entity_ancestors(requested.id) a
        CROSS JOIN LATERAL (SELECT id FROM space WHERE id=a.id AND account_id IS NOT NULL OFFSET 0) root
        WHERE requested.id=p_space AND a.entity_type='space' ORDER BY a.depth LIMIT 1)
        AND (pa.expires_at IS NULL OR pa.expires_at>now()))))
  SELECT DISTINCT pe.entitlement,NULL::integer FROM active_plans p
  CROSS JOIN LATERAL (SELECT pe.entitlement FROM plan_entitlement pe
    WHERE p.ids IS NOT NULL AND pe.plan_id=ANY(p.ids) OFFSET 0) pe
  JOIN entity_type_config cfg ON cfg.entity_type='account'
    AND cfg.options#>>ARRAY['entitlements',pe.entitlement,'scope']='space'
$$;

-- Template scope is inclusive: creating the first body child must take authoring policy.
CREATE OR REPLACE FUNCTION authoring_scope(p_id uuid) RETURNS uuid LANGUAGE plpgsql STABLE AS $$
DECLARE scope_ uuid;
BEGIN
  SELECT authoring_scope_id INTO scope_ FROM entity WHERE id=p_id;
  RETURN scope_;
END $$;
CREATE OR REPLACE FUNCTION authoring(p_id uuid) RETURNS boolean LANGUAGE plpgsql STABLE AS $$
BEGIN
  RETURN EXISTS(SELECT 1 FROM entity WHERE id=p_id AND authoring_scope_id IS NOT NULL);
END $$;
-- Structural narrowing only; the intent separately consumes the ordinary evaluator verdicts.

-- Missing UUIDs are new catalogs, so their exclusive prelude can precede INSERT.
-- Scope-less actor/account types naturally resolve to no containing space.
CREATE OR REPLACE FUNCTION trg_authoring_entity() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE scope_ uuid; old_scope uuid;
BEGIN
  IF (TG_OP='INSERT' AND NEW.authoring_scope_id IS NOT NULL)
     OR (TG_OP='UPDATE' AND NEW.authoring_scope_id IS DISTINCT FROM OLD.authoring_scope_id) THEN
    RAISE EXCEPTION 'authoring scope is a cache of position, not client state' USING ERRCODE='AKM09';
  END IF;
  IF TG_OP='UPDATE' AND NEW.parent_id IS NOT DISTINCT FROM OLD.parent_id AND NEW.entity_type<>'template' THEN
    scope_:=OLD.authoring_scope_id;
  ELSE scope_:=authoring_scope(NEW.parent_id); END IF;
  NEW.authoring_scope_id:=CASE WHEN NEW.entity_type='template' THEN NEW.id ELSE scope_ END;
  IF TG_OP='UPDATE' AND NEW.parent_id IS DISTINCT FROM OLD.parent_id THEN
    old_scope:=OLD.authoring_scope_id;
    IF NEW.entity_type<>'template' AND old_scope IS DISTINCT FROM scope_ THEN
      RAISE EXCEPTION 'copy, do not move across authoring scopes' USING ERRCODE='AKM04';
    END IF;
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER authoring_00_position BEFORE INSERT OR UPDATE OF parent_id, authoring_scope_id ON entity
  FOR EACH ROW EXECUTE FUNCTION trg_authoring_entity();
-- Numbered BEFORE triggers make position precede policy; the declaration guard pins their order.
CREATE OR REPLACE FUNCTION trg_template_construction() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE scope_ uuid; expected public.authz_entity_type; ptype public.authz_entity_type;
BEGIN
  scope_:=CASE WHEN NEW.entity_type='template' THEN authoring_scope(NEW.parent_id) ELSE NEW.authoring_scope_id END;
  IF NEW.entity_type='template' THEN
    SELECT e.entity_type INTO ptype FROM entity e WHERE e.id=NEW.parent_id;
    -- a pack is the innovation_pack entity type.
    IF ptype<>'platform' AND ptype<>'innovation_pack' AND NOT (ptype='space' AND NOT EXISTS(
      SELECT 1 FROM entity_ancestors(NEW.parent_id) WHERE entity_type='space' AND depth>0)) THEN
      RAISE EXCEPTION 'template scope must be platform, L0 or pack' USING ERRCODE='AKM05';
    END IF;
    IF scope_ IS NOT NULL THEN RAISE EXCEPTION 'nested template catalog' USING ERRCODE='AKM01'; END IF;
  END IF;
  IF scope_ IS NOT NULL THEN
    IF NOT COALESCE((SELECT allowed_in_template FROM entity_type_config WHERE entity_type=NEW.entity_type),false) THEN
      RAISE EXCEPTION 'entity type forbidden in authoring content' USING ERRCODE='AKM01';
    END IF;
    IF NEW.parent_id=scope_ THEN
      SELECT k.body_root_type INTO expected FROM template t JOIN template_kind k ON k.kind=t.kind WHERE t.id=scope_;
      IF expected IS DISTINCT FROM NEW.entity_type THEN
        RAISE EXCEPTION 'template body root does not match kind' USING ERRCODE='AKM05';
      END IF;
    END IF;
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER authoring_01_policy BEFORE INSERT OR UPDATE OF parent_id ON entity
  FOR EACH ROW WHEN (NEW.authoring_scope_id IS NOT NULL) EXECUTE FUNCTION trg_template_construction();
CREATE OR REPLACE FUNCTION template_ready(p_id uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
  SELECT COALESCE((SELECT (k.body_root_type IS NULL OR EXISTS(SELECT 1 FROM entity WHERE parent_id=t.id AND entity_type=k.body_root_type))
    AND NOT EXISTS(SELECT FROM entity_subtree(t.id) x JOIN document d USING(id) JOIN entity e USING(id) LEFT JOIN post p ON p.id=e.parent_id
      WHERE d.content_version=0 AND NOT (t.kind='space' AND p.id IS NOT NULL AND d.content_file_id IS NULL AND d.role IN ('content','response_default') AND d.doc_type IN ('richtext','excalidraw')))
    FROM template t JOIN template_kind k ON k.kind=t.kind WHERE t.id=p_id),false)
$$;
CREATE OR REPLACE FUNCTION trg_template_shape() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE kind_ template_kind; ptype public.authz_entity_type; parent_ uuid;
BEGIN
  SELECT * INTO kind_ FROM template_kind WHERE kind=NEW.kind;
  SELECT p.id,p.entity_type INTO parent_,ptype FROM entity e JOIN entity p ON p.id=e.parent_id WHERE e.id=NEW.id;
  -- a pack is the innovation_pack entity type; a space has no kind.
  IF ptype<>'platform' AND ptype<>'innovation_pack' AND NOT (ptype='space'
    AND NOT EXISTS(SELECT 1 FROM entity_ancestors(parent_) WHERE entity_type='space' AND depth>0)) THEN
    RAISE EXCEPTION 'template scope must be platform, L0 or pack' USING ERRCODE='AKM05';
  END IF;
  IF EXISTS(SELECT 1 FROM entity WHERE parent_id=NEW.id AND entity_type IS DISTINCT FROM kind_.body_root_type) THEN
    RAISE EXCEPTION 'kind change conflicts with body root' USING ERRCODE='AKM05';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER template_shape BEFORE INSERT OR UPDATE OF kind ON template
  FOR EACH ROW EXECUTE FUNCTION trg_template_shape();
CREATE OR REPLACE FUNCTION trg_template_default_shape() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE rule template_slot; target template;
BEGIN
  SELECT * INTO rule FROM template_slot WHERE slot=NEW.slot;
  IF NOT FOUND THEN RETURN NEW; END IF; -- FK supplies the missing declaration error.
  IF (SELECT entity_type FROM entity WHERE id=NEW.owner_entity_id) IS DISTINCT FROM rule.owner_type
     OR (rule.owner_root AND EXISTS(SELECT 1 FROM entity_ancestors(NEW.owner_entity_id) a
       WHERE a.depth>0 AND a.entity_type=rule.owner_type AND a.depth<COALESCE(
         (SELECT depth FROM entity_ancestors(NEW.owner_entity_id) WHERE entity_type='template'),2147483647))) THEN
    RAISE EXCEPTION 'default slot owner mismatch' USING ERRCODE='AKM06';
  END IF;
  IF NEW.template_id IS NOT NULL THEN
    SELECT * INTO target FROM template WHERE id=NEW.template_id;
    IF target.kind IS DISTINCT FROM rule.kind OR (rule.level IS NOT NULL AND (target.settings->>'level')::integer IS DISTINCT FROM rule.level) THEN
      RAISE EXCEPTION 'default template kind/level mismatch' USING ERRCODE='AKM06';
    END IF;
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER template_default_shape BEFORE INSERT OR UPDATE ON template_default
  FOR EACH ROW EXECUTE FUNCTION trg_template_default_shape();
-- Reuse binding validation when a referenced catalog changes after binding.
CREATE OR REPLACE FUNCTION trg_template_binding_shape() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  UPDATE template_default SET template_id=NEW.id WHERE template_id=NEW.id;
  RETURN NEW;
END $$;
CREATE TRIGGER template_binding_shape AFTER UPDATE OF kind,settings ON template
  FOR EACH ROW EXECUTE FUNCTION trg_template_binding_shape();
-- template_seed and its removal/integrity triggers are gone.
-- Binding declarations stay in attribute_type.options.bindings; one field per capability, not a new wrapper table.
CREATE OR REPLACE FUNCTION trg_outbox_template_scope() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.kind='outbox' AND EXISTS(SELECT 1 FROM jsonb_each(COALESCE(NEW.options->'bindings','{}')) b
    WHERE b.value->>'template_scope' IS NULL OR b.value->>'template_scope' NOT IN ('construction','product')) THEN
    RAISE EXCEPTION 'outbox binding must declare template_scope' USING ERRCODE='AKM07';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER outbox_template_scope BEFORE INSERT OR UPDATE ON attribute_type FOR EACH ROW EXECUTE FUNCTION trg_outbox_template_scope();

-- hierarchy + parent validation on the spine (AKH01/AKH02), depth bound
CREATE OR REPLACE FUNCTION trg_entity_validate() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE ptype public.authz_entity_type; maxd integer; d integer;
BEGIN
  IF TG_OP = 'UPDATE' AND NEW.entity_type <> OLD.entity_type THEN
    -- a tombstone or a parked actor keeps the identity, not the rule-read facts of its former type
    -- (every user and organization carries the contact fact).
    DELETE FROM entity_fact WHERE entity_id=OLD.id;
  END IF;
  IF NEW.parent_id = NEW.id THEN RETURN NEW; END IF; -- the platform, its own parent

  SELECT entity_type INTO ptype FROM entity WHERE id = NEW.parent_id;
  SELECT max_depth INTO maxd FROM entity_type_allowed_hierarchy WHERE parent_type = ptype AND child_type = NEW.entity_type;
  IF NOT FOUND THEN RAISE EXCEPTION '% may not be a child of %', NEW.entity_type, ptype USING ERRCODE='AKH02'; END IF;
  IF maxd IS NOT NULL THEN
    -- count consecutive ancestors of the same type
    WITH RECURSIVE up AS (
      SELECT e.id, e.parent_id, e.entity_type, 1 AS depth FROM entity e WHERE e.id = NEW.parent_id
      UNION ALL
      SELECT e.id, e.parent_id, e.entity_type, up.depth + 1 FROM entity e JOIN up ON e.id = up.parent_id
      WHERE up.entity_type = NEW.entity_type AND up.parent_id <> up.id -- walks stop where parent_id = id
    ) SELECT count(*) INTO d FROM up WHERE entity_type = NEW.entity_type;
    IF d > maxd THEN RAISE EXCEPTION 'max nesting depth % for %', maxd, NEW.entity_type USING ERRCODE='AKH04'; END IF;
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER entity_validate BEFORE INSERT OR UPDATE OF parent_id, entity_type ON entity
  FOR EACH ROW EXECUTE FUNCTION trg_entity_validate();

-- The reservation registry is the sole live source; frozen options is retired.
CREATE TYPE handle_reservation_scope AS ENUM ('root','all','space','post');
CREATE TABLE reserved_handle (
  scope handle_reservation_scope NOT NULL,
  handle text NOT NULL CHECK (handle<>''),
  -- Entity types a reservation does not apply to.
  exempt_entity_types public.authz_entity_type[] NOT NULL DEFAULT '{}',
  PRIMARY KEY (scope,handle)
);

-- Minting and explicit edits consume the same registry declaration and grammar.
CREATE FUNCTION handle_allowed(p_type public.authz_entity_type,p_parent uuid,p_handle text,
 p_prepared_parent_type public.authz_entity_type DEFAULT NULL) RETURNS boolean LANGUAGE sql STABLE AS $$
 WITH parent AS (SELECT COALESCE((SELECT entity_type FROM entity WHERE id=p_parent),p_prepared_parent_type) AS type)
 SELECT CASE WHEN parent.type IS NULL THEN NULL ELSE
  p_handle IS NOT NULL AND length(p_handle) BETWEEN 1 AND 64 AND p_handle ~ '^[a-z0-9](-?[a-z0-9])*$'
  AND NOT EXISTS(SELECT FROM reserved_handle r WHERE r.handle=p_handle
   AND NOT COALESCE(p_type = ANY(r.exempt_entity_types), false) AND
   (r.scope='all' OR(r.scope='root' AND NOT COALESCE(authoring(p_parent),false) AND
     (p_type IN ('user','organization','virtual_contributor','parked_actor') OR(p_type<>'template' AND parent.type='platform')))
    OR r.scope::text=parent.type::text)) END FROM parent;
$$;
-- Factories require a handle for every declared minted type/kind; raw inserts omitting
-- one are outside that protocol (the raw-insert gate and factory/seed census defend it).
CREATE FUNCTION handle_candidate(p_display_name text,p_attempt integer) RETURNS text LANGUAGE sql IMMUTABLE AS $$
  WITH normalized AS (
    SELECT COALESCE(NULLIF(trim(both '-' FROM left(regexp_replace(lower(COALESCE(p_display_name,'')),
      '[^a-z0-9]+','-','g'),64)),''),'entity') AS base,
      CASE WHEN p_attempt=0 THEN '' ELSE '-'||p_attempt END AS suffix
  ) SELECT rtrim(left(base,64-length(suffix)),'-')||suffix FROM normalized
$$;

CREATE FUNCTION mint_handle(p_type public.authz_entity_type,p_parent uuid,p_display_name text) RETURNS text LANGUAGE plpgsql AS $$
DECLARE candidates text[]; taken text[]; candidate text; n integer:=0;
BEGIN
 IF current_setting('transaction_isolation')<>'read committed' THEN RAISE EXCEPTION 'handle minting requires read committed' USING ERRCODE='AKN04'; END IF;
 IF p_parent IS NULL THEN RAISE EXCEPTION 'handle parent required' USING ERRCODE='AKN03'; END IF;
 IF NOT EXISTS(SELECT FROM entity WHERE id=p_parent) THEN RAISE EXCEPTION 'handle parent context missing' USING ERRCODE='AKN03'; END IF;
 LOOP -- each window of candidates is read as one keyed set, and the window doubles past earlier collisions
  candidates:=ARRAY(SELECT handle_candidate(p_display_name,i) FROM generate_series(n,2*n+15) i); n:=2*n+16;
  taken:=ARRAY(SELECT handle FROM entity WHERE entity_type=p_type AND parent_id=p_parent AND handle=ANY(candidates) UNION ALL
   SELECT handle FROM entity WHERE entity_type=p_type AND handle=ANY(candidates) AND p_type IN ('virtual_contributor','innovation_pack','innovation_hub'));
  FOREACH candidate IN ARRAY candidates LOOP
   IF candidate<>ALL(taken) AND handle_allowed(p_type,p_parent,candidate) THEN RETURN candidate; END IF; END LOOP;
 END LOOP;
END $$;

-- Row-local admission is immediate; namespace ownership is the two plain indexes.
CREATE FUNCTION trg_entity_handle_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.handle IS NOT NULL AND NOT handle_allowed(NEW.entity_type,NEW.parent_id,NEW.handle) THEN
  RAISE EXCEPTION 'invalid or reserved handle' USING ERRCODE='AKN03'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER entity_handle_guard BEFORE INSERT OR UPDATE OF parent_id,handle,entity_type ON entity
 FOR EACH ROW EXECUTE FUNCTION trg_entity_handle_guard();

-- Deleting a specialization removes its spine unless the spine has changed type.
CREATE OR REPLACE FUNCTION trg_specialization_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  DELETE FROM entity e USING entity_type_config c
    WHERE e.id=OLD.id AND c.entity_type=e.entity_type AND c.specialization_table=TG_TABLE_NAME;
  RETURN OLD;
END $$;
DO $$ DECLARE t text; BEGIN
  FOREACH t IN ARRAY ARRAY['"user"','organization','agent','account','guest','parked_actor','space','post','document','template']
  LOOP EXECUTE format('CREATE TRIGGER %s_spine_delete AFTER DELETE ON %s FOR EACH ROW EXECUTE FUNCTION trg_specialization_delete()', replace(t,'"',''), t); END LOOP;
END $$;

-- label cardinality per choice set (min/max per entity, per actor when per_actor)
CREATE OR REPLACE FUNCTION trg_label_cardinality() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE v choice_set; at attribute_type; o jsonb; per_actor boolean;
BEGIN
  SELECT vc.* INTO v FROM choice_set vc JOIN choice vv ON vv.choice_set_id = vc.id WHERE vv.id = NEW.value_id;
  SELECT * INTO at FROM attribute_type WHERE id = v.attribute_type_id;
  o := at.options || v.settings;
  per_actor := COALESCE((o->>'per_actor')::boolean, false);
  IF per_actor AND NEW.actor_id IS NULL THEN RAISE EXCEPTION 'choice_set % is per-actor', at.name USING ERRCODE='AKC01'; END IF;
  IF NOT per_actor AND NEW.actor_id IS NOT NULL THEN RAISE EXCEPTION 'choice_set % is not per-actor', at.name USING ERRCODE='AKC02'; END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER label_cardinality BEFORE INSERT ON label FOR EACH ROW EXECUTE FUNCTION trg_label_cardinality();

-- account hosting: root spaces (parent = platform) MUST carry account_id; nested spaces and VC
-- knowledge bases MUST NOT. Checked at COMMIT (deferred) so conversions root↔nested can update
-- entity.parent_id and space.account_id in either order inside one transaction.
-- A space has no kind; packs, hubs, knowledge bases and the forum are entity types of their own.
CREATE OR REPLACE FUNCTION space_hosting_check(p_id uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE ptype public.authz_entity_type; parent_id_ uuid; acct uuid;
BEGIN
 SELECT p.id,p.entity_type,sp.account_id INTO parent_id_,ptype,acct
 FROM entity e JOIN entity p ON p.id=e.parent_id JOIN space sp ON sp.id=e.id WHERE e.id=p_id;
 IF NOT FOUND THEN RETURN; END IF;
 IF authoring(parent_id_) THEN
  IF acct IS NOT NULL THEN RAISE EXCEPTION 'authoring space cannot have account' USING ERRCODE='AKM01'; END IF;
  RETURN;
 END IF;
 IF ptype<>'platform' AND acct IS NOT NULL THEN RAISE EXCEPTION 'nested space must not carry account_id' USING ERRCODE='AKS01'; END IF;
 IF ptype='platform' AND acct IS NULL THEN
  RAISE EXCEPTION 'space cannot be placed under %',ptype USING ERRCODE='AKS02';
 END IF;
END $$;
CREATE OR REPLACE FUNCTION trg_space_hosting() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE child_ uuid;
BEGIN
 PERFORM space_hosting_check(NEW.id);
 FOR child_ IN SELECT e.id FROM entity e JOIN space s ON s.id=e.id WHERE e.parent_id=NEW.id LOOP
  PERFORM space_hosting_check(child_);
 END LOOP;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER space_hosting AFTER INSERT OR UPDATE OF account_id ON space
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION trg_space_hosting();
CREATE OR REPLACE FUNCTION public.post_response_check(p_id uuid, p_content_kind public.authz_entity_kind) RETURNS void LANGUAGE plpgsql AS $$
DECLARE parent_post post;
BEGIN
  SELECT pp.* INTO parent_post FROM post pp JOIN entity e ON e.parent_id = pp.id WHERE e.id = p_id;
  IF NOT FOUND THEN RETURN; END IF;
  IF parent_post.response_kind IS NULL THEN RAISE EXCEPTION 'parent post accepts no responses' USING ERRCODE='AKP01'; END IF;
  IF p_content_kind <> parent_post.response_kind THEN RAISE EXCEPTION 'response kind % does not match parent policy %', p_content_kind, parent_post.response_kind USING ERRCODE='AKP02'; END IF;
END $$;

CREATE OR REPLACE FUNCTION trg_post_response() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN PERFORM post_response_check(NEW.id, NEW.content_kind); RETURN NEW; END $$;
CREATE TRIGGER post_response BEFORE INSERT OR UPDATE OF content_kind, response_kind ON post FOR EACH ROW EXECUTE FUNCTION trg_post_response();

-- Registry-owned document type/engine mapping; consumers never carry a second map.
CREATE FUNCTION public.document_engine(p_doc_type public.authz_entity_kind)
RETURNS text LANGUAGE plpgsql STABLE SECURITY INVOKER
SET search_path=pg_catalog,public AS $$
DECLARE result text;
BEGIN
 SELECT options#>>ARRAY['document_types',p_doc_type::text,'engine'] INTO result
 FROM public.entity_type_config WHERE entity_type='document';
 IF result IS NULL THEN RAISE EXCEPTION 'undeclared document type %',p_doc_type USING ERRCODE='AKP03'; END IF;
 RETURN result;
END $$;
REVOKE ALL ON FUNCTION public.document_engine(public.authz_entity_kind) FROM PUBLIC;

-- Structural subset/immutability only; the shared Draft 2020 compiler validates the policy schema.
CREATE OR REPLACE FUNCTION public.trg_post_document_policy()
RETURNS trigger LANGUAGE plpgsql SECURITY INVOKER
SET search_path=pg_catalog,public AS $$
DECLARE allowed jsonb; item jsonb; seen text[] := '{}'; doc_type_ public.authz_entity_kind;
BEGIN
 allowed:=NEW.response_policy->'allowed_document_types';
 IF TG_OP='UPDATE' AND (NEW.response_kind IS DISTINCT FROM OLD.response_kind
   OR allowed IS DISTINCT FROM OLD.response_policy->'allowed_document_types') AND NOT public.authoring(NEW.id) THEN
   RAISE EXCEPTION 'response kind and allowed document types are immutable' USING ERRCODE='AKP04';
 END IF;
 IF NEW.response_kind IS DISTINCT FROM 'document' THEN
   IF allowed IS NOT NULL THEN RAISE EXCEPTION 'document types require document responses' USING ERRCODE='AKP03'; END IF;
   RETURN NEW;
 END IF;
 IF allowed IS NULL OR jsonb_typeof(allowed)<>'array' THEN
   RAISE EXCEPTION 'document responses require allowed document types' USING ERRCODE='AKP03';
 END IF;
 IF jsonb_array_length(allowed)=0 THEN RAISE EXCEPTION 'allowed document types cannot be empty' USING ERRCODE='AKP03'; END IF;
 FOR item IN SELECT value FROM jsonb_array_elements(allowed) LOOP
   IF jsonb_typeof(item)<>'string' OR (item#>>'{}')=ANY(seen) THEN
     RAISE EXCEPTION 'allowed document types must be unique strings' USING ERRCODE='AKP03';
   END IF;
   BEGIN
     doc_type_:=(item#>>'{}')::public.authz_entity_kind;
   EXCEPTION WHEN invalid_text_representation THEN
     RAISE EXCEPTION 'undeclared document type %',item#>>'{}' USING ERRCODE='AKP03';
   END;
   PERFORM public.document_engine(doc_type_);
   seen:=array_append(seen,item#>>'{}');
 END LOOP;
 RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION public.trg_post_document_policy() FROM PUBLIC;
CREATE TRIGGER post_document_policy BEFORE INSERT OR UPDATE OF response_kind,response_policy ON post
 FOR EACH ROW EXECUTE FUNCTION trg_post_document_policy();


-- A new credential needs a role declared for its holder and resource.
CREATE OR REPLACE FUNCTION public.trg_credential_holders() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog,public AS $$
BEGIN
  IF authoring(NEW.resource_id) THEN
    RAISE EXCEPTION 'authoring content cannot carry credentials' USING ERRCODE='AKM01';
  END IF;
  IF NOT credential_role_admitted(NEW.resource_id,NEW.role,NEW.actor_type) THEN
    RAISE EXCEPTION 'role % is not admitted on this resource',NEW.role USING ERRCODE='AKR01';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER credential_holders BEFORE INSERT ON credential FOR EACH ROW EXECUTE FUNCTION trg_credential_holders();
-- The one fill trigger, the exception to the no-trigger rule. It sets both types from entity on every insert and
-- every change of the holder or resource, overwriting a caller's value; a missing entity leaves NULL and fails NOT NULL.
CREATE FUNCTION trg_credential_fill_types() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  SELECT e.entity_type INTO NEW.actor_type FROM entity e WHERE e.id=NEW.actor_id;
  SELECT e.entity_type INTO NEW.resource_type FROM entity e WHERE e.id=NEW.resource_id;
  RETURN NEW;
END $$;
CREATE TRIGGER credential_00_fill_types BEFORE INSERT OR UPDATE OF actor_id, resource_id ON credential
  FOR EACH ROW EXECUTE FUNCTION trg_credential_fill_types();


-- CUMULATIVE MEMBERSHIP: a member of a space is a member of every ancestor space. Checked at COMMIT (deferred) on
-- grant, on revoke (the children must go first or together) and on reparent of a space subtree (a move that breaks it fails).
-- One generic deferred guard: a credential whose role row sets
-- requires_same_role_in_parent needs the same role on its resource's parent, at every level of the subtree.
CREATE OR REPLACE FUNCTION membership_chain_check(p_actor uuid, p_resource uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE bad uuid;
BEGIN
  IF NOT EXISTS (SELECT 1 FROM entity WHERE id = p_actor) OR NOT EXISTS (SELECT 1 FROM entity WHERE id = p_resource) THEN RETURN; END IF;
  SELECT (r.demand).resource INTO bad FROM public.authz_credential_role_selection(ARRAY(
    SELECT ROW(c.resource_id,c.role,ROW('exact',c.actor_type)::public.authz_actor_selector)::public.authz_credential_role_key
    FROM entity_subtree(p_resource) x JOIN credential c ON c.actor_id=p_actor AND c.resource_id=x.id
    JOIN entity e ON e.id=x.id
    WHERE NOT EXISTS (SELECT FROM credential p WHERE p.actor_id=p_actor
      AND p.role::public.authz_relation=c.role::public.authz_relation AND p.resource_id=e.parent_id)
  ),false,false) r WHERE (r.policy).requires_same_role_in_parent LIMIT 1;
  IF bad IS NOT NULL THEN RAISE EXCEPTION 'role on % requires the same role on its parent', bad USING ERRCODE='AKR04'; END IF;
END $$;
CREATE OR REPLACE FUNCTION trg_credential_membership_chain() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM membership_chain_check(COALESCE(NEW.actor_id, OLD.actor_id), COALESCE(NEW.resource_id, OLD.resource_id));
  RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER credential_membership_chain AFTER INSERT OR UPDATE OR DELETE ON credential
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION trg_credential_membership_chain();


-- a post's stage must belong to its container: the nearest ancestor up to and including the nearest space that owns a core.stage
-- choice set (board post = task columns, space = flow tabs), else the nearest space — so any container type (board, folder, …)
-- between a post and its space is a hierarchy row, not a rule; spaces are boundaries (a subspace never borrows its parent's flow)
CREATE OR REPLACE FUNCTION post_stage_owner(p_post uuid) RETURNS uuid LANGUAGE sql STABLE AS $$
  SELECT COALESCE(
    (SELECT a.id FROM entity_ancestors(p_post) a
      WHERE a.depth > 0
        AND a.depth <= COALESCE((SELECT min(s.depth) FROM entity_ancestors(p_post) s WHERE s.entity_type = 'space' AND s.depth > 0), 2147483647)
        AND EXISTS (SELECT 1 FROM choice_set v JOIN attribute_type t ON t.id = v.attribute_type_id
                    WHERE v.owner_entity_id = a.id AND t.namespace = 'core' AND t.name = 'stage')
      ORDER BY a.depth LIMIT 1),
    entity_space(p_post))
$$;
CREATE OR REPLACE FUNCTION post_stage_check(p_post uuid, p_stage uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE owner_ uuid;
BEGIN
  IF p_stage IS NULL THEN RETURN; END IF;
  SELECT v.owner_entity_id INTO owner_ FROM choice vv JOIN choice_set v ON v.id = vv.choice_set_id WHERE vv.id = p_stage;
  IF owner_ IS DISTINCT FROM post_stage_owner(p_post) THEN RAISE EXCEPTION 'stage does not belong to the post''s container' USING ERRCODE='AKV02'; END IF;
END $$;
CREATE OR REPLACE FUNCTION trg_post_stage_owner() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN PERFORM post_stage_check(NEW.id, NEW.stage_id); RETURN NEW; END $$;
CREATE TRIGGER post_stage_owner BEFORE INSERT OR UPDATE OF stage_id ON post FOR EACH ROW EXECUTE FUNCTION trg_post_stage_owner();

-- REPARENT (movePost / moveSpace / conversions): the moved node AND its subtree are re-checked at COMMIT — hosting,
-- response kind, response depth (entity_type_allowed_hierarchy.max_depth), stage ownership, cumulative membership.
-- movePost remaps stage_id (NULL or a target stage) in the same transaction.
CREATE OR REPLACE FUNCTION post_subtree_check(p_root uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE n record; maxd integer; d integer;
BEGIN
  SELECT h.max_depth INTO maxd FROM entity_type_allowed_hierarchy h WHERE h.parent_type = 'post' AND h.child_type = 'post';
  FOR n IN SELECT p.id, p.content_kind, p.stage_id FROM entity_subtree(p_root) x JOIN post p ON p.id = x.id LOOP
    PERFORM post_response_check(n.id, n.content_kind);
    PERFORM post_stage_check(n.id, n.stage_id);
    IF maxd IS NOT NULL THEN
      WITH RECURSIVE up AS (
        SELECT e.id, e.parent_id, e.entity_type, 1 AS depth FROM entity e WHERE e.id = (SELECT parent_id FROM entity WHERE id = n.id)
        UNION ALL
        SELECT e.id, e.parent_id, e.entity_type, up.depth + 1 FROM entity e JOIN up ON e.id = up.parent_id
        WHERE up.entity_type = 'post' AND up.parent_id <> up.id -- walks stop where parent_id = id
      ) SELECT count(*) INTO d FROM up WHERE entity_type = 'post';
      IF d > maxd THEN RAISE EXCEPTION 'max nesting depth % for post % after move', maxd, n.id USING ERRCODE='AKH04'; END IF;
    END IF;
  END LOOP;
END $$;
CREATE OR REPLACE FUNCTION trg_entity_reparent() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE a uuid;
BEGIN
  IF NOT EXISTS (SELECT 1 FROM entity WHERE id = NEW.id) THEN RETURN NULL; END IF;
  IF NEW.entity_type = 'space' THEN
    PERFORM space_hosting_check(NEW.id);
  END IF;
  -- a move re-checks every holder in the moved subtree against requires_same_role_in_parent.
  FOR a IN SELECT DISTINCT c.actor_id FROM credential c JOIN entity_subtree(NEW.id) x ON x.id = c.resource_id LOOP
    PERFORM membership_chain_check(a, NEW.id);
  END LOOP;
  PERFORM post_subtree_check(NEW.id);
  RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER entity_reparent AFTER UPDATE OF parent_id ON entity
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION trg_entity_reparent();

-- bucket of an entity = nearest ancestor (inclusive) with a storage_bucket row
CREATE OR REPLACE FUNCTION entity_bucket(p_id uuid) RETURNS uuid LANGUAGE sql STABLE AS $$
  SELECT a.id FROM entity_ancestors(p_id) a JOIN storage_bucket b ON b.entity_id = a.id ORDER BY a.depth LIMIT 1;
$$;
-- AKF01: an authorizing link may only point at a file in the owner's bucket
CREATE OR REPLACE FUNCTION trg_file_ref_bucket() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF (SELECT bucket_id FROM file WHERE id = NEW.file_id) IS DISTINCT FROM entity_bucket(NEW.owner_entity_id) THEN
    RAISE EXCEPTION 'file % is not in the bucket of %', NEW.file_id, NEW.owner_entity_id USING ERRCODE='AKF01';
  END IF;
  RETURN NEW;
END $$;
-- link_role checks immutable MXC identity first.
CREATE TRIGGER link_z_file_bucket BEFORE INSERT OR UPDATE OF file_id, owner_entity_id ON link
  FOR EACH ROW WHEN (NEW.file_id IS NOT NULL) EXECUTE FUNCTION trg_file_ref_bucket();

-- The portable witness survives removal of server-only bindings on external export.
CREATE OR REPLACE FUNCTION blueprint_document_keys(p_blueprint jsonb)
RETURNS SETOF text LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE node jsonb; content_keys text[] := '{}'; key_ text;
BEGIN
  IF jsonb_typeof(COALESCE(p_blueprint->'nodes','[]'::jsonb)) IS DISTINCT FROM 'array' THEN
    RAISE EXCEPTION 'blueprint nodes must be an array' USING ERRCODE='AKB01';
  END IF;
  FOR node IN SELECT value FROM jsonb_array_elements(COALESCE(p_blueprint->'nodes','[]'::jsonb)) LOOP
    IF node->>'type'<>'document' OR node ? 'adopt' THEN CONTINUE; END IF;
    IF jsonb_typeof(node#>'{data,has_content}') IS DISTINCT FROM 'boolean' THEN
      RAISE EXCEPTION 'document content witness required' USING ERRCODE='AKB01';
    END IF;
    key_:=node->>'key';
    IF node#>'{data,has_content}'='true'::jsonb THEN
      IF jsonb_typeof(p_blueprint->'artifacts'->key_) IS DISTINCT FROM 'object' THEN
        RAISE EXCEPTION 'uncaptured nonblank document' USING ERRCODE='AKB01';
      END IF;
      content_keys:=array_append(content_keys,key_);
      RETURN NEXT key_;
    END IF;
  END LOOP;
  IF EXISTS (SELECT 1 FROM jsonb_object_keys(COALESCE(p_blueprint->'artifacts','{}'::jsonb)) a(key)
             WHERE NOT (a.key=ANY(content_keys)))
     OR EXISTS (SELECT 1 FROM jsonb_object_keys(COALESCE(p_blueprint#>'{bindings,documents}','{}'::jsonb)) a(key)
                WHERE NOT (a.key=ANY(content_keys))) THEN
    RAISE EXCEPTION 'artifact or capture binding has no nonblank document' USING ERRCODE='AKB01';
  END IF;
END $$;
-- deleting a stage/column reflows its posts to the lowest-ordered sibling when one exists;
-- skipped when the owning entity is being deleted (spine cascade — its posts go in the same statement)
CREATE OR REPLACE FUNCTION trg_stage_reflow() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE tgt uuid; owner_ uuid;
BEGIN
  SELECT owner_entity_id INTO owner_ FROM choice_set WHERE id = OLD.choice_set_id;
  IF NOT FOUND OR (owner_ IS NOT NULL AND NOT EXISTS (SELECT 1 FROM entity WHERE id = owner_)) THEN RETURN OLD; END IF;
  SELECT id INTO tgt FROM choice WHERE choice_set_id = OLD.choice_set_id AND id <> OLD.id ORDER BY sort_order LIMIT 1;
  IF tgt IS NULL THEN
    RETURN OLD;
  END IF;
  UPDATE post SET stage_id = tgt WHERE stage_id = OLD.id;
  UPDATE space SET current_stage_id = tgt WHERE current_stage_id = OLD.id;
  RETURN OLD;
END $$;
CREATE TRIGGER stage_reflow BEFORE DELETE ON choice FOR EACH ROW EXECUTE FUNCTION trg_stage_reflow();


-- Maintain one parent per transaction; startup completes the maintenance before opening ingress.
-- ATTACH holds SHARE UPDATE EXCLUSIVE on the parent, compatible with reader ACCESS SHARE;
-- only the default/new partitions are locked exclusively. Never DETACH the default or use
-- CREATE TABLE PARTITION OF here: both require ACCESS EXCLUSIVE on the live parent.
-- ATTACH copies the parent's foreign keys and takes SHARE ROW EXCLUSIVE on each table they reference.
-- Periodic jobs bound lock waits to 200ms and defer to the next tick; startup blocks before ingress.
-- A write already routed to default can fail its partition constraint if ATTACH commits
-- first (SQLSTATE 23514); that row is not written. Default writes are anomalous: created_at
-- is outside the pre-created window or the sweeper has not run. Callers do not automatically
-- retry or re-route this write; maintain the window before ingress/import. A new transaction
-- would re-evaluate routing, so this is a no-retry policy, not a claim that fresh routing cannot work.
-- Historical ETL must provision its full created_at range first; the current signature only
-- provisions current/future months and needs range support before historical loading.
CREATE OR REPLACE FUNCTION ensure_partitions(p_table text, p_months_ahead integer) RETURNS integer LANGUAGE plpgsql AS $$
DECLARE m date; part text; created integer := 0;
BEGIN
  FOR i IN 0..p_months_ahead LOOP
    m := date_trunc('month', now())::date + (i || ' months')::interval;
    part := format('%s_%s', p_table, to_char(m, 'YYYY_MM'));
    CONTINUE WHEN EXISTS (SELECT 1 FROM pg_class WHERE relname = part);
    EXECUTE format('CREATE TABLE %I (LIKE %I INCLUDING ALL EXCLUDING IDENTITY)', part, p_table);
    -- Preserve a GENERATED ALWAYS identity's values on the rows moved out of the default partition.
    EXECUTE format('WITH mv AS (DELETE FROM %I WHERE created_at >= %L AND created_at < %L RETURNING *) INSERT INTO %I OVERRIDING SYSTEM VALUE SELECT * FROM mv', p_table || '_default', m, m + interval '1 month', part);
    EXECUTE format('ALTER TABLE %I ATTACH PARTITION %I FOR VALUES FROM (%L) TO (%L)', p_table, part, m, m + interval '1 month');
    -- PostgreSQL CREATE TRIGGER: statement triggers are not cloned to partitions.
    -- https://www.postgresql.org/docs/18/sql-createtrigger.html
    -- Match the parent's installed structural protection; there is no table-name list.
    IF EXISTS (SELECT 1 FROM pg_trigger t JOIN pg_proc f ON f.oid=t.tgfoid
      WHERE t.tgrelid=to_regclass(format('public.%I',p_table))
        AND f.pronamespace='public'::regnamespace AND f.proname='reject_truncate'
        AND NOT t.tgisinternal AND t.tgtype=34 AND t.tgnargs=0) THEN
      EXECUTE format('CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON %I FOR EACH STATEMENT EXECUTE FUNCTION reject_truncate()',part);
    END IF;
    created := created + 1;
  END LOOP;
  RETURN created;
END $$;

-- ----------------------------------------------------------------------------
-- 12. SEED — choice sets of the model itself (rows, not code)
-- ----------------------------------------------------------------------------


CREATE TRIGGER post_kind_link_role BEFORE INSERT OR UPDATE OF options ON post_kind
 FOR EACH ROW EXECUTE FUNCTION public.link_role_reference_guard();


CREATE TYPE public.authz_carrier AS (
  kind public.authz_entity_kind,
  live boolean
);

CREATE FUNCTION public.actor_active(p_actor uuid) RETURNS boolean
AS '$libdir/algebra_native_v01',$$graph_actor_active$$
LANGUAGE c STABLE PARALLEL UNSAFE;
REVOKE ALL ON FUNCTION public.actor_active(uuid) FROM PUBLIC;

CREATE FUNCTION public.authz_kind(p_entity uuid) RETURNS public.authz_entity_kind
LANGUAGE plpgsql STABLE AS $$
BEGIN
  RETURN (public.authz_native_carrier(p_entity)).kind;
END $$;
REVOKE ALL ON FUNCTION public.authz_kind(uuid) FROM PUBLIC;

-- Agency direction is declared separately from whether an actor-held credential may
-- be consumed by those principals. The resolved role row honours resource overlays.


CREATE FUNCTION public.attribute_applies(t public.attribute_type,
  p_type public.authz_entity_type,p_kind public.authz_entity_kind)
RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT (cardinality(t.allowed_entity_types)=0 OR p_type=ANY(t.allowed_entity_types))
   AND (NOT t.actor_only OR EXISTS(SELECT FROM public.entity_type_config c
     WHERE c.entity_type=p_type AND c.is_actor))
   AND (t.allowed_post_kinds IS NULL OR (p_type='post'::public.authz_entity_type
     AND COALESCE(p_kind=ANY(t.allowed_post_kinds),false)))
$$;
CREATE OR REPLACE FUNCTION trg_attribute_storage() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE options_ jsonb; lifecycle_ jsonb; field_ text; declared_ boolean;
BEGIN
  IF TG_TABLE_NAME='entity_actor_attribute' AND TG_OP<>'INSERT' THEN
    SELECT options->'lifecycle' INTO lifecycle_ FROM attribute_type WHERE id=OLD.attribute_type_id;
    IF lifecycle_ IS NOT NULL THEN
      IF TG_OP='DELETE' THEN
        IF NOT (lifecycle_->>'deletable')::boolean THEN
          RAISE EXCEPTION 'actor state lifecycle forbids deletion' USING ERRCODE='AKX07'; END IF;
      ELSE
        -- The OLD declaration owns identity: moving the key or type cannot reset a family.
        IF ROW(NEW.entity_id,NEW.actor_id,NEW.attribute_type_id,NEW.state_key)
          IS DISTINCT FROM ROW(OLD.entity_id,OLD.actor_id,OLD.attribute_type_id,OLD.state_key) THEN
          RAISE EXCEPTION 'actor state lifecycle identity is immutable' USING ERRCODE='AKX07'; END IF;
        FOR field_ IN SELECT jsonb_array_elements_text(lifecycle_->'immutable') LOOP
          IF NEW.value->field_ IS DISTINCT FROM OLD.value->field_ THEN
            RAISE EXCEPTION 'actor state lifecycle field is immutable' USING ERRCODE='AKX07'; END IF;
        END LOOP;
        IF NEW.value IS DISTINCT FROM OLD.value AND
          (NEW.value->>'state' IS NOT DISTINCT FROM OLD.value->>'state'
           OR NOT COALESCE((lifecycle_#>ARRAY['transitions',OLD.value->>'state']) ? (NEW.value->>'state'),false)) THEN
          RAISE EXCEPTION 'actor state lifecycle transition is not declared' USING ERRCODE='AKX07'; END IF;
      END IF;
    END IF;
  END IF;
  IF TG_OP='DELETE' THEN RETURN OLD; END IF;
  IF NOT EXISTS (SELECT 1 FROM attribute_type t JOIN entity e ON e.id=NEW.entity_id
    LEFT JOIN post p ON p.id=e.id WHERE t.id=NEW.attribute_type_id AND attribute_applies(t,e.entity_type,p.content_kind)) THEN
    RAISE EXCEPTION 'attribute not allowed on entity kind' USING ERRCODE='AKB01';
  END IF;
  IF TG_TABLE_NAME='entity_actor_attribute' THEN
    SELECT options INTO options_ FROM attribute_type WHERE id=NEW.attribute_type_id;
    IF options_ ? 'lifecycle' AND (jsonb_typeof(NEW.value->'state') IS DISTINCT FROM 'string'
      OR NOT COALESCE(options_#>'{lifecycle,transitions}' ? (NEW.value->>'state'),false)) THEN
      RAISE EXCEPTION 'actor state lifecycle state is not declared' USING ERRCODE='AKX07'; END IF;
    IF COALESCE((options_->>'self_keyed')::boolean,false) AND NEW.actor_id<>NEW.entity_id THEN
      RAISE EXCEPTION 'self-keyed actor state requires matching entity and actor' USING ERRCODE='AKB01';
    END IF;
    IF NEW.state_key<>'' AND NOT COALESCE((options_->>'keyed')::boolean,false) THEN
      RAISE EXCEPTION 'non-empty state key requires a keyed attribute declaration' USING ERRCODE='AKB01';
    END IF;
  END IF;
  IF EXISTS(SELECT 1 FROM attribute_type WHERE id=NEW.attribute_type_id AND options ? 'storage') THEN
    RAISE EXCEPTION 'attribute declaration uses a dedicated storage carrier' USING ERRCODE='AKS04';
  END IF;
  IF TG_TABLE_NAME='entity_actor_attribute' THEN
    IF NEW.authz_delegation_mask IS DISTINCT FROM NULL THEN
      SELECT t.authz_masks_acting INTO declared_ FROM public.attribute_type t
        WHERE t.id=NEW.attribute_type_id;
      IF declared_ IS DISTINCT FROM true OR EXISTS (
        SELECT FROM (VALUES(NEW.entity_id),(NEW.actor_id)) a(id)
        WHERE NOT EXISTS (
          SELECT FROM public.entity e JOIN public.entity_type_config c USING(entity_type)
          WHERE e.id=a.id AND c.is_actor
        )
      ) THEN
        RAISE EXCEPTION 'delegation mask requires a declared actor relationship' USING ERRCODE='23514';
      END IF;
    END IF;
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER attribute_storage BEFORE INSERT OR UPDATE OF attribute_type_id,entity_id,value ON entity_attribute
  FOR EACH ROW EXECUTE FUNCTION trg_attribute_storage();
CREATE TRIGGER actor_attribute_storage BEFORE INSERT OR UPDATE OF attribute_type_id,entity_id,actor_id,state_key,value,authz_delegation_mask OR DELETE ON entity_actor_attribute
  FOR EACH ROW EXECUTE FUNCTION trg_attribute_storage();


-- AKX06 is the device-binding refusal: adapters map the SQLSTATE to hard 401 M_UNKNOWN_TOKEN.
-- Read only the verified transaction identity; call at the terminal bound read/write boundary.
CREATE FUNCTION message_assert_device_binding(p_kind uuid DEFAULT NULL) RETURNS void LANGUAGE plpgsql AS $$
DECLARE effective_ uuid; device_ text; client_ text; family_ uuid;
BEGIN
 IF nullif(current_setting('app.actor',true),'') IS NULL
  OR nullif(current_setting('app.message_device',true),'') IS NULL
  OR nullif(current_setting('app.message_transport',true),'') IS NULL
  OR nullif(current_setting('app.message_client_id',true),'') IS NULL
  OR nullif(current_setting('app.message_consent_request_id',true),'') IS NULL THEN
  RAISE EXCEPTION 'message device identity must be bound before assertion' USING ERRCODE='AKX02';
 END IF;
 effective_:=bound_actor();
 device_:=current_setting('app.message_device');
 client_:=current_setting('app.message_client_id');
 family_:=current_setting('app.message_consent_request_id')::uuid;
 IF NOT EXISTS(SELECT 1 FROM entity_actor_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
  WHERE a.entity_id=effective_ AND a.actor_id=effective_ AND t.namespace='core' AND t.name='matrix_device'
   AND a.state_key=device_ AND a.value->>'client_id'=client_
   AND (a.value->>'consent_request_id')::uuid=family_
   AND a.value->>'state'='live') THEN
  RAISE EXCEPTION 'device binding is absent, not live, or belongs to another consent family' USING ERRCODE='AKX06';
 END IF;
EXCEPTION WHEN invalid_text_representation THEN
 RAISE EXCEPTION 'device binding contains an invalid consent family' USING ERRCODE='AKX06';
END $$;
-- Operational projection, narrowing and dependency producers are mandatory
-- inputs. An absent producer raises.
CREATE TYPE public.authz_binding AS (
  requester uuid,
  effective uuid,
  evaluated uuid
);
CREATE TYPE public.authz_demand AS (
  target uuid,
  privilege public.authz_privilege
);
CREATE TYPE public.authz_proof AS (
  grant_id bigint,
  criterion bigint,
  origin uuid,
  privilege public.authz_privilege,
  path uuid[],
  base_privilege public.authz_privilege,
  implication_id bigint
);
CREATE TYPE public.authz_decision AS (
  target uuid,
  privilege public.authz_privilege,
  allowed boolean,
  proofs public.authz_proof[]
);
CREATE TYPE public.authz_subject_decision AS (
  subject uuid,
  target uuid,
  privilege public.authz_privilege,
  proofs public.authz_proof[]
);
-- Algebra proofs above do not identify credential witnesses. These dependency
-- rows are a separate conservative closure, including absent/negative inputs.
CREATE TYPE public.authz_support AS (
  holder uuid,
  relation public.authz_relation,
  resource uuid,
  credential_id uuid,
  principal_path uuid[],
  valid_until timestamptz
);

-- Compose after typed credential.role and the subject declaration family.
-- Assignment admission is a write concern. Entry-role support and issuer do not
-- filter Held. Every credential has the one expiry cutoff: statement start in a read-only transaction (a read),
-- transaction start otherwise (an intent), as the native entries.
-- No SET clause: callers' indexed holder/resource filters must inline into this
-- projection. Every referenced relation, type and function is schema-qualified.
CREATE FUNCTION public.authz_credential_support_rows()
RETURNS SETOF public.authz_support
LANGUAGE sql STABLE AS $$
  SELECT c.actor_id,c.role::public.authz_relation,c.resource_id,c.id,'{}'::uuid[],c.expires_at
  FROM public.credential c
  WHERE (c.expires_at IS NULL OR c.expires_at>CASE WHEN pg_catalog.current_setting('transaction_read_only')='on' THEN pg_catalog.statement_timestamp() ELSE pg_catalog.transaction_timestamp() END)
$$;
REVOKE ALL ON FUNCTION public.authz_credential_support_rows() FROM PUBLIC;

CREATE FUNCTION public.authz_credential_supports(p_holders uuid[])
RETURNS SETOF public.authz_support
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, public AS $$
BEGIN
  IF EXISTS (SELECT FROM unnest(p_holders) h(id) WHERE NOT EXISTS (
      SELECT FROM public.entity e JOIN public.entity_type_config cfg USING(entity_type)
      WHERE e.id=h.id AND cfg.is_actor)) THEN
    RAISE EXCEPTION 'credential input requires declared holders' USING ERRCODE='22023';
  END IF;
  RETURN QUERY SELECT s.* FROM public.authz_credential_support_rows() s
    WHERE s.holder=ANY(p_holders) ORDER BY s.credential_id;
END $$;
REVOKE ALL ON FUNCTION public.authz_credential_supports(uuid[]) FROM PUBLIC;


-- The actor and resource are both supplied by the acting question.
CREATE FUNCTION public.actor_acts_for(p_requester uuid,p_subject uuid)
RETURNS boolean LANGUAGE sql STABLE SET search_path=pg_catalog,public AS $$
  SELECT CASE
    WHEN p_requester=p_subject THEN public.actor_active(p_requester)
    WHEN NOT public.actor_active(p_requester) OR NOT public.actor_active(p_subject) THEN false
    ELSE EXISTS (
      SELECT FROM public.authz_credential_role_selection(ARRAY(
        SELECT DISTINCT ROW(r.id,v.relation::public.authz_credential_role,
          ROW('exact',a.entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
        FROM public.entity a CROSS JOIN public.entity r
        JOIN public.entity_type_config c ON c.entity_type=r.entity_type AND c.principal_capable AND c.is_actor
        JOIN public.authz_credential_support_rows() v ON v.holder=a.id AND v.resource=r.id
        WHERE a.id=p_requester AND r.id=p_subject
      ),true) rule WHERE (rule.policy).acts_for
    )
  END
$$;
REVOKE ALL ON FUNCTION public.actor_acts_for(uuid,uuid) FROM PUBLIC;


-- A scoped relationship is not a principal: its mask remains a per-verdict constraint.
CREATE FUNCTION public.delegation_grant_for(p_requester uuid,p_effective uuid)
RETURNS public.authz_delegation_mask LANGUAGE sql STABLE AS $$
  SELECT g.authz_delegation_mask FROM public.entity_actor_attribute g
  JOIN public.attribute_type t ON t.id=g.attribute_type_id AND t.authz_masks_acting
  WHERE g.entity_id=p_requester AND g.actor_id=p_effective
    AND g.authz_delegation_mask IS DISTINCT FROM NULL
    AND public.actor_active(p_requester) AND public.actor_active(p_effective)
$$;
REVOKE ALL ON FUNCTION public.delegation_grant_for(uuid,uuid) FROM PUBLIC;


-- Viewer entry points require a complete transaction-bound pair, including anonymous reads.
CREATE FUNCTION bound_requester() RETURNS uuid LANGUAGE plpgsql STABLE AS $$
DECLARE requester_ uuid; actor_ uuid;
BEGIN
 BEGIN
  requester_:=nullif(current_setting('app.requester',true),'')::uuid;
  actor_:=nullif(current_setting('app.actor',true),'')::uuid;
 EXCEPTION WHEN invalid_text_representation THEN
  RAISE EXCEPTION 'invalid bound acting identity' USING ERRCODE='AKZ01';
 END;
 IF requester_ IS NULL OR actor_ IS NULL THEN
  RAISE EXCEPTION 'bound acting identity required' USING ERRCODE='AKZ01';
 END IF;
 RETURN requester_;
END $$;
CREATE FUNCTION bound_actor() RETURNS uuid LANGUAGE plpgsql STABLE AS $$
BEGIN
 PERFORM bound_requester();
 RETURN current_setting('app.actor')::uuid;
END $$;

CREATE OR REPLACE FUNCTION account_entitlements(p_accounts uuid[])
RETURNS TABLE(account uuid, entitlement text, quantity integer, usage integer) LANGUAGE sql STABLE AS $$
  WITH requested AS MATERIALIZED (SELECT DISTINCT unnest(p_accounts) AS id),
  counted(source,step,agents) AS (VALUES ('hosted_root_spaces','spaces',false),('hosted_actors','children',true),('hosted_catalogs','children',false)), -- the usage sources counted here, each by its step
  catalogue AS MATERIALIZED (
    SELECT options->'entitlements' AS rules FROM entity_type_config WHERE entity_type='account'
  ), hosted AS MATERIALIZED (
    SELECT a.id AS account,s.id,e.entity_type::text AS kind
    FROM requested a
    CROSS JOIN LATERAL (SELECT s.id FROM space s WHERE s.account_id=a.id OFFSET 0) s
    CROSS JOIN LATERAL (SELECT e.entity_type FROM entity e WHERE e.id=s.id AND e.authoring_scope_id IS NULL OFFSET 0) e
  ), targets AS (
    SELECT id,'account'::authz_entity_type AS scope FROM requested
    UNION ALL SELECT id,'space'::authz_entity_type FROM hosted
  ), assigned AS MATERIALIZED (
    SELECT t.id,t.scope,p.entitlement,p.quantity,(SELECT rules FROM catalogue)->p.entitlement AS rule
    FROM targets t CROSS JOIN LATERAL (
      SELECT pa.plan_id FROM plan_assignment pa
      WHERE pa.target_entity_id=t.id AND (pa.expires_at IS NULL OR pa.expires_at>now()) OFFSET 0
    ) pa CROSS JOIN LATERAL (
      SELECT lp.id FROM license_plan lp WHERE lp.id=pa.plan_id AND lp.enabled AND lp.scope=t.scope OFFSET 0
    ) lp CROSS JOIN LATERAL (
      SELECT p.entitlement,p.quantity FROM plan_entitlement p WHERE p.plan_id=lp.id OFFSET 0
    ) p
  ), grants AS MATERIALIZED ( -- like legacy's account licence rows: 0 where no plan grants a counted entitlement
    SELECT r.id,c.key AS entitlement,c.value AS rule,k.step,k.agents,CASE WHEN count(a.id)>count(a.quantity) THEN NULL ELSE COALESCE(max(a.quantity),0) END AS quantity
    FROM requested r CROSS JOIN jsonb_each((SELECT rules FROM catalogue)) c LEFT JOIN counted k ON k.source=c.value#>>'{usage,source}' LEFT JOIN assigned a ON a.id=r.id AND a.scope='account' AND a.entitlement=c.key
    WHERE c.value->>'scope'='account' GROUP BY r.id,c.key,c.value,k.step,k.agents HAVING count(a.id)>0 OR k.step IS NOT NULL
  ), flags AS (
    SELECT DISTINCT ON (a.id) a.id,a.entitlement FROM assigned a
    WHERE a.scope='space' AND a.rule->>'scope'='space' AND a.rule ? 'usage_priority'
    ORDER BY a.id,(a.rule->>'usage_priority')::integer DESC,a.entitlement
  ), spaces AS (
    SELECT h.account,h.kind,f.entitlement,count(*)::integer AS used
    FROM hosted h LEFT JOIN flags f ON f.id=h.id
    GROUP BY h.account,h.kind,f.entitlement
  ), space_usage AS (
    SELECT g.id,g.entitlement,sum(s.used)::integer AS used
    FROM grants g JOIN spaces s ON s.account=g.id
    WHERE g.step='spaces'
      AND (SELECT options->'entitlement' FROM entity_type_config WHERE entity_type='space')->s.kind ? g.entitlement
      AND CASE WHEN g.rule#>'{usage,effective_entitlement}' IS NOT NULL
        THEN s.entitlement=g.rule#>>'{usage,effective_entitlement}' ELSE s.kind=g.rule#>>'{usage,kind}' END
    GROUP BY g.id,g.entitlement
  ), children AS (
    SELECT g.id,g.kind,g.agents,count(*) FILTER (WHERE NOT g.agents OR a.id IS NOT NULL)::integer AS used
    FROM (SELECT DISTINCT id,rule#>>'{usage,kind}' AS kind,agents FROM grants WHERE step='children') g
    CROSS JOIN LATERAL (
      SELECT e.id FROM entity e WHERE e.parent_id=g.id AND e.entity_type::text=g.kind OFFSET 0
    ) e LEFT JOIN LATERAL (SELECT a.id FROM agent a WHERE a.id=e.id AND g.agents OFFSET 0) a ON true
    GROUP BY g.id,g.kind,g.agents
  )
  SELECT g.id,g.entitlement,g.quantity,CASE g.step WHEN 'spaces' THEN COALESCE(s.used,0) WHEN 'children' THEN COALESCE(c.used,0) END
  FROM grants g LEFT JOIN space_usage s ON s.id=g.id AND s.entitlement=g.entitlement
  LEFT JOIN children c ON c.id=g.id AND c.kind=g.rule#>>'{usage,kind}' AND c.agents=g.agents
  ORDER BY g.id,g.entitlement
$$;

CREATE FUNCTION entitlement_catalog() RETURNS jsonb LANGUAGE sql STABLE AS $$
  SELECT COALESCE(jsonb_agg(jsonb_build_object('name',r.key,'usagePriority',r.value->'usage_priority',
    'effectiveEntitlement',r.value#>'{usage,effective_entitlement}',
    'creationKinds',COALESCE((SELECT jsonb_agg(jsonb_build_object('entityType',t.entity_type,'kind',m.key)
      ORDER BY t.entity_type,m.key) FROM entity_type_config t,
      LATERAL jsonb_each(t.options->'entitlement') m
      WHERE m.value ? r.key),'[]'::jsonb)) ORDER BY r.key),'[]'::jsonb)
  FROM entity_type_config c,LATERAL jsonb_each(c.options->'entitlements') r WHERE c.entity_type='account'
$$;
CREATE FUNCTION space_plan_quota(p_plans uuid[],p_kind public.authz_entity_kind) RETURNS text LANGUAGE sql STABLE AS $$
  WITH catalog AS (
    SELECT key,value FROM entity_type_config c,LATERAL jsonb_each(c.options->'entitlements')
    WHERE c.entity_type='account'
  )
  SELECT quota.key FROM plan_entitlement pe
  JOIN license_plan lp ON lp.id=pe.plan_id AND lp.enabled AND lp.scope='space'
  JOIN catalog flag ON flag.key=pe.entitlement AND flag.value->>'scope'='space'
  JOIN catalog quota ON quota.value#>>'{usage,effective_entitlement}'=flag.key
  JOIN entity_type_config c ON c.entity_type='space' AND c.options->'entitlement'->(p_kind::text) ? quota.key
  WHERE pe.plan_id=ANY(p_plans)
  ORDER BY (flag.value->>'usage_priority')::integer DESC NULLS LAST,quota.key LIMIT 1
$$;

CREATE FUNCTION space_creation_plans(p_accounts uuid[],p_kinds public.authz_entity_kind[])
RETURNS TABLE(account uuid,kind public.authz_entity_kind,plan_id uuid,entitlement text) LANGUAGE sql STABLE AS $$
  WITH kinds AS MATERIALIZED (
    SELECT k.kind,q.quota,q.flag,q.priority
    FROM unnest(p_kinds) k(kind)
    CROSS JOIN (SELECT options->'entitlement' AS rules FROM entity_type_config WHERE entity_type='space') s
    CROSS JOIN (
      SELECT q.quota,q.rules->q.quota#>>'{usage,effective_entitlement}' AS flag,
        (q.rules->(q.rules->q.quota#>>'{usage,effective_entitlement}')->>'usage_priority')::integer AS priority
      FROM (SELECT c.options->'entitlements' AS rules,jsonb_object_keys(c.options->'entitlements') AS quota
        FROM entity_type_config c WHERE c.entity_type='account') q
      WHERE q.rules->(q.rules->q.quota#>>'{usage,effective_entitlement}')->>'scope'='space'
    ) q
    WHERE s.rules->(k.kind::text) ? q.quota
  ), options AS MATERIALIZED (
    SELECT DISTINCT ON (k.kind,p.id) k.kind,p.id,k.quota,p.auto_assign_to,
      k.priority
    FROM kinds k
    CROSS JOIN LATERAL (SELECT pe.plan_id FROM plan_entitlement pe WHERE pe.entitlement=k.flag OFFSET 0) pe
    CROSS JOIN LATERAL (SELECT p.id,p.auto_assign_to FROM license_plan p
      WHERE p.id=pe.plan_id AND p.enabled AND p.scope='space' OFFSET 0) p
    ORDER BY k.kind,p.id,k.priority DESC NULLS LAST,k.quota
  ), accounts AS (
    SELECT a.id,o.entity_type
    FROM unnest(p_accounts) x(id)
    CROSS JOIN LATERAL (SELECT e.id,e.parent_id FROM entity e WHERE e.id=x.id OFFSET 0) a
    CROSS JOIN LATERAL (SELECT e.entity_type FROM entity e WHERE e.id=a.parent_id OFFSET 0) o
  ), ranked AS MATERIALIZED (
    SELECT o.*,dense_rank() OVER (PARTITION BY o.kind ORDER BY o.priority DESC NULLS LAST,o.quota) AS rank
    FROM options o
  ), defaults AS (
    SELECT d.kind,t.entity_type,min(d.rank) AS rank
    FROM ranked d CROSS JOIN LATERAL (SELECT unnest(d.auto_assign_to) AS entity_type) t
    GROUP BY d.kind,t.entity_type
  )
  SELECT a.id,r.kind,r.id,r.quota
  FROM accounts a CROSS JOIN ranked r
  LEFT JOIN defaults d ON d.kind=r.kind AND d.entity_type=a.entity_type
  WHERE d.rank IS NULL OR r.rank<=d.rank
$$;

-- Same canonical assignment rule, retaining one typed owner/kind identity.
CREATE OR REPLACE FUNCTION assign_space_base_plans(p_space uuid,p_actor uuid,p_plan uuid)
RETURNS void LANGUAGE plpgsql AS $$
DECLARE account_ uuid; owner_type public.authz_entity_type; kind_ public.authz_entity_kind:='space'; plans uuid[];
BEGIN
  -- a space has no kind; its entitlement key is the space key of the space type's options.
  SELECT s.account_id,o.entity_type INTO account_,owner_type FROM space s
    JOIN entity a ON a.id=s.account_id JOIN entity o ON o.id=a.parent_id WHERE s.id=p_space;
  IF NOT FOUND THEN RAISE EXCEPTION 'base plans require a hosted space' USING ERRCODE='AKL02'; END IF;
  SELECT array_agg(id ORDER BY id) INTO plans FROM (
    SELECT id FROM license_plan WHERE enabled AND scope='space'
      AND (id=p_plan OR owner_type=ANY(auto_assign_to)) ORDER BY id) p;
  IF p_plan IS NOT NULL AND (NOT p_plan=ANY(COALESCE(plans,'{}')) OR
    space_plan_quota(plans,kind_) IS DISTINCT FROM space_plan_quota(ARRAY[p_plan],kind_)) THEN
    RAISE EXCEPTION 'selected plan unavailable or promoted by defaults' USING ERRCODE='AKL02';
  END IF;
  INSERT INTO plan_assignment(plan_id,target_entity_id,assigned_by)
    SELECT id,p_space,p_actor FROM unnest(plans) p(id) WHERE NOT EXISTS(
      SELECT 1 FROM plan_assignment a WHERE a.plan_id=p.id AND a.target_entity_id=p_space AND a.expires_at IS NULL);
END $$;



-- A narrowing verdict, never an alternative grant. Receipt success precedes this pending-command path.


-- Trusted DB callers, as for bound_actor: the stamp rejects unstamped/stale context, not arbitrary SQL forgery.


-- The operation verdict and descriptor expansion are shared by every requested file in this statement.


-- Readability-only operand discovery never evaluates bucket administration.
CREATE TYPE public.authz_file_access_row AS (
  id uuid,
  can_read boolean,
  can_read_upload_metadata boolean,
  can_admin boolean
);

CREATE OR REPLACE FUNCTION public.authz_file_access(p_files uuid[],p_admin boolean,
  p_owner uuid DEFAULT NULL,p_slot text DEFAULT NULL)
RETURNS TABLE(accesses public.authz_file_access_row[],owner_readable boolean,matches bigint)
LANGUAGE plpgsql STABLE SECURITY INVOKER SET search_path=pg_catalog,public SET plan_cache_mode=force_generic_plan AS $$
DECLARE
  binding_ public.authz_binding := ROW(public.bound_requester(),public.bound_actor(),NULL)::public.authz_binding;
  face_ boolean := p_slot IN ('avatar','banner','banner_wide','card');
BEGIN
  IF p_admin IS NULL THEN
    RAISE EXCEPTION 'file access mode is required' USING ERRCODE='22023';
  END IF;
  -- one keyed owner/slot read for both checks.
  -- The plan is reused across file IDs. The same statement resolves the scoped name and byte proofs.
  RETURN QUERY WITH files AS MATERIALIZED (
    SELECT id,bucket_id,created_by,owner_entity_id FROM public.file WHERE id=ANY(p_files)
  ), refs AS MATERIALIZED (
    -- the file's one owner is the owner the file read permission reads.
    SELECT f.id AS file_id,f.owner_entity_id AS owner_id FROM files f WHERE f.owner_entity_id IS NOT NULL
  ), faces AS MATERIALIZED (
    SELECT p.entity_id AS owner_id,v.slot,v.file_id
    FROM (SELECT r.owner_id FROM refs r UNION SELECT p_owner WHERE face_) s
    JOIN LATERAL (SELECT p.entity_id,p.avatar_file_id,p.banner_file_id,p.banner_wide_file_id,p.card_file_id
      FROM public.profile p WHERE p.entity_id=s.owner_id OFFSET 0) p ON true
    CROSS JOIN LATERAL (VALUES ('avatar',p.avatar_file_id),('banner',p.banner_file_id),
      ('banner_wide',p.banner_wide_file_id),('card',p.card_file_id)) v(slot,file_id)
    WHERE v.file_id=ANY(p_files)
  ), owner_proofs AS MATERIALIZED (
    SELECT r.file_id,r.owner_id,v.privilege FROM refs r
    CROSS JOIN LATERAL (SELECT 'READ'::public.authz_privilege privilege
      UNION ALL SELECT 'READ_META' WHERE EXISTS (
        SELECT FROM faces p WHERE p.owner_id=r.owner_id AND p.file_id=r.file_id)) v
  ), scope AS (
    SELECT 'READ'::public.authz_privilege privilege WHERE p_owner IS NOT NULL
    UNION ALL SELECT 'READ_META' WHERE p_owner IS NOT NULL AND face_
  ), demands AS (
    SELECT o.owner_id AS target,o.privilege FROM owner_proofs o
    UNION ALL SELECT f.bucket_id,'FILE_DELETE' FROM files f WHERE p_admin
    UNION ALL SELECT p_owner,s.privilege FROM scope s
  ), answers AS MATERIALIZED (
    SELECT d.* FROM public.authz_evaluate(ARRAY(
      SELECT ROW(d.target,d.privilege)::public.authz_demand FROM demands d),false) d
  ), occurrences AS (
    SELECT p.owner_id FROM faces p WHERE p.owner_id=p_owner AND p.file_id=p_files[1] AND p.slot=p_slot
    UNION ALL SELECT d.id FROM public.document d WHERE d.id=p_owner AND p_slot='preview' AND d.preview_file_id=p_files[1]
    UNION ALL SELECT g.id FROM public.gallery_item g WHERE g.owner_entity_id=p_owner AND g.file_id=p_files[1] AND p_slot='gallery'
    UNION ALL SELECT r.owner_id FROM refs r WHERE r.owner_id=p_owner AND r.file_id=p_files[1] AND p_slot='attachment'
    UNION ALL SELECT m.id FROM public.message m WHERE m.scope_id=p_owner AND m.media_file_id=p_files[1] AND p_slot='media'
    UNION ALL SELECT d.id FROM public.document d WHERE d.id=p_owner AND p_slot='content' AND d.content_file_id=p_files[1]
    UNION ALL SELECT l.id FROM public.link l WHERE l.owner_entity_id=p_owner AND l.file_id=p_files[1] AND p_slot='link'
    UNION ALL SELECT a.id FROM public.attestation a WHERE a.subject_entity_id=p_owner AND a.payload_file_id=p_files[1] AND p_slot='payload'
  ), readable_files AS (
    SELECT DISTINCT o.file_id FROM owner_proofs o JOIN answers d
      ON d.target=o.owner_id AND d.privilege=o.privilege AND d.allowed
  ), access_rows AS (
    SELECT f.id,
      -- the creator reads their own live file, owned or not, after any grace, as themself or
      -- fully delegated (no act-as mask; the evaluator call above admits the pair). Only a creator match tests delegation.
      rf.file_id IS NOT NULL OR COALESCE(binding_.effective=f.created_by AND (binding_.requester=binding_.effective
        OR public.actor_acts_for(binding_.requester,binding_.effective)),false) AS can_read,
      COALESCE(binding_.effective=f.created_by,false) OR adm.target IS NOT NULL AS can_metadata,
      adm.target IS NOT NULL AS can_admin
    FROM files f LEFT JOIN readable_files rf ON rf.file_id=f.id
    LEFT JOIN answers adm ON adm.target=f.bucket_id AND adm.privilege='FILE_DELETE' AND adm.allowed
  )
  SELECT ARRAY(SELECT ROW(r.id,r.can_read,r.can_metadata,r.can_admin)::public.authz_file_access_row
    FROM access_rows r ORDER BY r.id),
    COALESCE((SELECT bool_or(d.allowed AND d.target=p_owner AND d.privilege IN(SELECT s.privilege FROM scope s))
      FROM answers d),false),
    (SELECT count(*) FROM occurrences);
END $$;

CREATE OR REPLACE FUNCTION public.file_read_set(p_actor uuid,p_files uuid[])
RETURNS TABLE(id uuid,can_read boolean) LANGUAGE plpgsql STABLE SECURITY INVOKER
SET search_path=pg_catalog,public AS $$
BEGIN
  IF p_actor IS DISTINCT FROM public.bound_actor() THEN
    RAISE EXCEPTION 'alternate file-read identity is not admitted' USING ERRCODE='0A000';
  END IF;
  RETURN QUERY SELECT r.id,r.can_read
  FROM public.authz_file_access(p_files,false) a
  CROSS JOIN LATERAL unnest(a.accesses) r;
END $$;

-- Full access composes metadata/admin answers without duplicating readability policy.
CREATE OR REPLACE FUNCTION public.file_access_set(p_actor uuid,p_files uuid[])
RETURNS TABLE(id uuid,can_read boolean,can_read_upload_metadata boolean,can_admin boolean)
LANGUAGE plpgsql STABLE SECURITY INVOKER SET search_path=pg_catalog,public AS $$
BEGIN
  IF p_actor IS DISTINCT FROM public.bound_actor() THEN
    RAISE EXCEPTION 'alternate file-access identity is not admitted' USING ERRCODE='0A000';
  END IF;
  RETURN QUERY SELECT r.id,r.can_read,r.can_read_upload_metadata,r.can_admin
  FROM public.authz_file_access(p_files,true) a
  CROSS JOIN LATERAL unnest(a.accesses) r;
END $$;

-- An MXC selects exactly its original room. Other file owners must never widen
-- that locator's audience through another occurrence. Before association only
-- the creator reads it, and the creator reads their own live file through any locator.
-- One evaluator call answers a statement's whole locator set, read by link id; an unknown locator returns no row.
CREATE OR REPLACE FUNCTION public.matrix_media_access(p_actor uuid,p_locators uuid[])
RETURNS TABLE(locator uuid,file_id uuid,can_read boolean)
LANGUAGE plpgsql STABLE SECURITY INVOKER SET search_path=pg_catalog,public AS $$
DECLARE binding_ public.authz_binding := public.authz_bound_identity();
BEGIN
 IF p_actor IS DISTINCT FROM binding_.effective THEN
  RAISE EXCEPTION 'alternate media-read identity is not admitted' USING ERRCODE='0A000';
 END IF;
 RETURN QUERY WITH locators AS MATERIALIZED (
  SELECT l.id,l.file_id,l.owner_entity_id AS owner,t.id AS room_id,
   l.role=public.link_protocol_role('mxc_avatar') AS is_avatar,
   public.face_is_fixed(c.options) AS fixed_face,c.read_field_privileges AS fields
  FROM (SELECT k.id,k.file_id,k.owner_entity_id,k.role FROM public.link k WHERE k.id=ANY(p_locators) OFFSET 0) l -- by id alone
  LEFT JOIN public.room t ON t.id=l.owner_entity_id
  LEFT JOIN public.entity e ON e.id=l.owner_entity_id
  LEFT JOIN public.entity_type_config c ON c.entity_type=e.entity_type
  WHERE l.role IN (public.link_protocol_role('mxc'),public.link_protocol_role('mxc_avatar'))
 ), occurrences AS MATERIALIZED ( -- a room locator's messages, read as one set by locator
  SELECT DISTINCT m.media_locator_id AS id,m.scope_id,m.media_file_id FROM public.message m
  WHERE m.media_locator_id=ANY(ARRAY(SELECT l.id FROM locators l WHERE NOT l.is_avatar AND l.room_id IS NOT NULL))
 ), demands AS MATERIALIZED ( -- an avatar: READ or READ_META, and every avatar read-field privilege (gate); a room: READ
  SELECT l.id,l.owner AS target,w.privilege,w.gate FROM locators l
  CROSS JOIN LATERAL (VALUES('READ'::public.authz_privilege,false),('READ_META',false)
   UNION ALL SELECT r.privilege,true FROM unnest(l.fields) r WHERE r.field='avatar') w(privilege,gate)
  WHERE l.is_avatar
  UNION ALL SELECT l.id,l.room_id,'READ',false FROM locators l WHERE NOT l.is_avatar AND l.room_id IS NOT NULL
 ), answers AS ( -- evaluated first, even for no demand: the call admits the bound acting identity
  SELECT COALESCE(array_agg(ROW(d.target,d.privilege)::public.authz_demand) FILTER (WHERE d.allowed),'{}') AS allowed
  FROM public.authz_evaluate(ARRAY(SELECT ROW(d.target,d.privilege)::public.authz_demand FROM demands d),false) d
 )
 SELECT r.* FROM answers a CROSS JOIN LATERAL (
  SELECT l.id,l.file_id,COALESCE(v.ok AND CASE WHEN l.is_avatar THEN NOT l.fixed_face AND l.file_id=p.avatar_file_id
    ELSE o.id IS NOT NULL END,false)
   OR COALESCE(f.created_by=binding_.effective AND (SELECT binding_.requester=binding_.effective
    OR public.actor_acts_for(binding_.requester,binding_.effective)),false) -- the binding's fact, once
  FROM locators l LEFT JOIN (
   SELECT d.id,bool_or(x.target IS NOT NULL AND NOT d.gate) AND bool_and(x.target IS NOT NULL OR NOT d.gate) AS ok
   FROM demands d LEFT JOIN unnest(a.allowed) x ON x.target=d.target AND x.privilege=d.privilege GROUP BY d.id
  ) v ON v.id=l.id
  LEFT JOIN occurrences o ON o.id=l.id AND o.scope_id=l.room_id AND o.media_file_id=l.file_id
  LEFT JOIN public.profile p ON p.entity_id=l.owner LEFT JOIN public.file f ON f.id=l.file_id OFFSET 0
 ) r;
END $$;


-- Identity discovery is one statement; the returned operands grant no permission themselves.


-- Only this checked prelude writes the temporary lock-facts relation. It contains no verdict.


CREATE OR REPLACE FUNCTION platform_id() RETURNS uuid LANGUAGE sql STABLE AS $$
  SELECT id FROM public.entity WHERE parent_id=id
$$;

-- One static typed grammar; aliases retain their existing separate contract.
-- CrdSpaceRoutes:104 and CrdSubspaceRoutes:85 use challenges and opportunities.
CREATE VIEW public.entity_route_declarations AS
 SELECT r.parent_types::public.authz_entity_type[] AS parent_types,r.child_type::public.authz_entity_type AS child_type,
  r.child_kind::text AS child_kind,r.prefix::text[] AS prefix,r.global_handle::boolean AS global_handle,
  r.via_type::public.authz_entity_type AS via_type,r.fixed_handle::text AS fixed_handle,
  r.min_level::integer AS min_level,r.max_level::integer AS max_level
 FROM (VALUES
  ('{platform}','user',NULL::text,ARRAY['user'],false,NULL,NULL,NULL::integer,NULL::integer),
  ('{platform}','organization',NULL,ARRAY['organization'],false,NULL,NULL,NULL,NULL),
  ('{platform,account}','virtual_contributor',NULL,ARRAY['vc'],true,NULL,NULL,NULL,NULL),
  -- Packs and hubs are parented on their account with platform-wide handles.
  ('{platform,account}','innovation_pack',NULL,ARRAY['innovation-packs'],true,NULL,NULL,NULL,NULL),
  ('{platform,account}','innovation_hub',NULL,ARRAY['hub'],true,NULL,NULL,NULL,NULL),
  ('{platform}','space',NULL,'{}'::text[],false,NULL,NULL,NULL,NULL),
  ('{platform}','template',NULL,ARRAY['admin','templates'],false,NULL,NULL,NULL,NULL),
  ('{space}','space',NULL,ARRAY['challenges'],false,NULL,NULL,1,1),
  ('{space}','space',NULL,ARRAY['opportunities'],false,NULL,NULL,2,NULL),
  ('{virtual_contributor}','knowledge_base',NULL,'{}'::text[],false,NULL,NULL,NULL,NULL),
  ('{innovation_pack}','template',NULL,'{}'::text[],false,NULL,NULL,NULL,NULL),
  ('{space}','template',NULL,ARRAY['settings','templates'],false,NULL,NULL,NULL,NULL),
  ('{platform}','forum',NULL,'{}'::text[],false,NULL,'forum',NULL,NULL),
  ('{forum}','forum_category',NULL,'{}'::text[],false,NULL,NULL,NULL,NULL),
  ('{forum}','post',NULL,ARRAY['discussion'],false,'forum_category',NULL,NULL,NULL),
  ('{space}','post','event',ARRAY['calendar'],false,NULL,NULL,NULL,NULL),
  ('{space,knowledge_base}','post','!event',ARRAY['collaboration'],false,NULL,NULL,NULL,NULL),
  ('{space,knowledge_base}','document','richtext',ARRAY['memos'],false,NULL,NULL,NULL,NULL),
  ('{space,knowledge_base}','document','excalidraw',ARRAY['whiteboards'],false,NULL,NULL,NULL,NULL),
  ('{post}','post',NULL,ARRAY['posts'],false,NULL,NULL,NULL,NULL),
  ('{post}','document',NULL,'{}'::text[],false,NULL,NULL,NULL,NULL),
  ('{template}',NULL,NULL,'{}'::text[],false,NULL,NULL,NULL,NULL)
 ) r(parent_types,child_type,child_kind,prefix,global_handle,via_type,fixed_handle,min_level,max_level);

CREATE FUNCTION entity_route_rules(p_parent_type public.authz_entity_type,p_parent_kind text,
 p_body_type public.authz_entity_type,p_space_level integer)
RETURNS TABLE(child_type public.authz_entity_type,child_kind text,prefix text[],global_handle boolean,canonical boolean,
 via_type public.authz_entity_type,fixed_handle text)
LANGUAGE sql IMMUTABLE AS $$
 SELECT COALESCE(r.child_type,p_body_type),r.child_kind,r.prefix,r.global_handle,true,r.via_type,r.fixed_handle
 FROM public.entity_route_declarations r WHERE p_parent_type=ANY(r.parent_types)
  AND (r.min_level IS NULL OR p_space_level>=r.min_level)
  AND (r.max_level IS NULL OR p_space_level<=r.max_level)
  AND (r.child_type IS NOT NULL OR p_body_type IS NOT NULL)
$$;

CREATE FUNCTION entity_route_kind_matches(p_rule text,p_kind text) RETURNS boolean
LANGUAGE sql IMMUTABLE AS $$
 SELECT p_rule IS NULL OR CASE p_rule WHEN '!event' THEN p_kind<>'event' ELSE p_rule=p_kind END
$$;

-- Structural match before disclosure; a missing entity step is terminal NULL.
-- Existing reservation applicability retains client-owned tails; no routing whitelist.
-- A fixed child has a lookup key only when the path selects its declared segment.
CREATE OR REPLACE FUNCTION public.entity_by_path(p_handles text[])
RETURNS TABLE(id uuid,entity_type public.authz_entity_type,handle text,depth integer) LANGUAGE sql STABLE AS $$
WITH RECURSIVE walk AS (
 SELECT e.id,e.entity_type,e.handle::text,0 AS depth,0 AS space_level,public.authz_kind(e.id) AS kind
 FROM public.entity e
 WHERE e.id=public.platform_id() AND cardinality(p_handles)>0
 UNION ALL
 SELECT COALESCE(child.id,fixed.id),COALESCE(child.entity_type,fixed.entity_type),child.handle::text,
  w.depth+cardinality(rule.prefix)+1,
  CASE WHEN COALESCE(child.entity_type,fixed.entity_type)='space' THEN w.space_level+1 ELSE 0 END,
  public.authz_kind(COALESCE(child.id,fixed.id))
 FROM walk w LEFT JOIN LATERAL (
  SELECT t.body_root_type FROM public.template_kind t
  WHERE w.kind IS NOT NULL AND w.depth<cardinality(p_handles) AND t.kind=w.kind OFFSET 0
 ) body ON true
 CROSS JOIN LATERAL (
  SELECT r.*,p_handles[w.depth+cardinality(r.prefix)+1] AS segment
  FROM public.entity_route_rules(w.entity_type,w.kind::text,body.body_root_type,w.space_level) r
  WHERE w.id IS NOT NULL AND w.depth+cardinality(r.prefix)<cardinality(p_handles)
   AND p_handles[w.depth+1:w.depth+cardinality(r.prefix)]=r.prefix
   AND CASE WHEN r.fixed_handle IS NOT NULL THEN r.fixed_handle=p_handles[w.depth+cardinality(r.prefix)+1]
            ELSE cardinality(r.prefix)>0 OR (public.handle_allowed(r.child_type,w.id,p_handles[w.depth+1]) AND NOT EXISTS(
    SELECT FROM public.entity_route_rules(w.entity_type,w.kind::text,body.body_root_type,w.space_level) marker
    WHERE marker.prefix[1]=p_handles[w.depth+1] OR marker.fixed_handle=p_handles[w.depth+1])) END
  OFFSET 0
 ) rule
 LEFT JOIN LATERAL (
  SELECT c.id,c.entity_type,c.handle FROM public.entity c
  WHERE rule.fixed_handle IS NULL AND NOT rule.global_handle
   AND c.entity_type=rule.child_type AND c.handle=rule.segment AND c.id<>c.parent_id
   AND c.parent_id=CASE WHEN rule.via_type IS NULL THEN w.id ELSE (
    SELECT (array_agg(v.id))[1]
    FROM (SELECT e.id FROM public.entity e
          WHERE e.parent_id=w.id AND e.entity_type=rule.via_type AND e.id<>e.parent_id OFFSET 0) v
    CROSS JOIN LATERAL (SELECT e.id FROM public.entity e
     WHERE e.parent_id=v.id AND e.entity_type=rule.child_type AND e.handle=rule.segment AND e.id<>e.parent_id
     OFFSET 0) candidate
    WHERE public.entity_route_kind_matches(rule.child_kind,public.authz_kind(candidate.id)::text)
    HAVING count(*)=1) END
  UNION ALL
  SELECT c.id,c.entity_type,c.handle FROM public.entity c
  WHERE rule.fixed_handle IS NULL AND rule.global_handle
   AND c.entity_type=rule.child_type AND c.handle=rule.segment AND c.id<>c.parent_id
  OFFSET 0
 ) child ON public.entity_route_kind_matches(rule.child_kind,public.authz_kind(child.id)::text)
 LEFT JOIN LATERAL (SELECT f.id,f.entity_type FROM public.entity f
  WHERE rule.fixed_handle=rule.segment
   AND f.entity_type=rule.child_type AND f.parent_id=w.id AND f.handle IS NULL AND f.id<>f.parent_id
   AND public.entity_route_kind_matches(rule.child_kind,public.authz_kind(f.id)::text)
  OFFSET 0) fixed ON true
)
SELECT id,entity_type,handle,depth FROM walk WHERE depth>0 ORDER BY depth
$$;


-- ----------------------------------------------------------------------------
-- 14. FACTORIES: identity graphs and structural blueprints (app intents own authorization)
-- ----------------------------------------------------------------------------

-- Factories resolve declared addressability; the immediate row guard uses the actual type/parent key.
CREATE FUNCTION mint_entity_handle(p_type public.authz_entity_type,p_parent uuid,p_display_name text,p_doc_type public.authz_entity_kind DEFAULT NULL,p_handle text DEFAULT NULL)
RETURNS text LANGUAGE plpgsql SECURITY INVOKER SET search_path=pg_catalog,public,pg_temp AS $$
DECLARE policy text;
BEGIN
  IF p_type='document' AND p_doc_type IS NOT NULL THEN PERFORM document_engine(p_doc_type); END IF;
  SELECT CASE WHEN options ? 'handle_by_kind' THEN options->'handle_by_kind'->>p_doc_type::text
    ELSE options->>'handle' END INTO policy FROM entity_type_config WHERE entity_type=p_type;
  IF policy IS NULL THEN RAISE EXCEPTION 'addressability kind required' USING ERRCODE='AKN03'; END IF;
  IF policy='minted' THEN
    RETURN COALESCE(p_handle,mint_handle(p_type,p_parent,p_display_name));
  ELSIF policy='none' AND p_handle IS NOT NULL THEN
    RAISE EXCEPTION 'entity kind is not addressable' USING ERRCODE='AKN03';
  END IF;
  RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION mint_entity_handle(public.authz_entity_type,uuid,text,public.authz_entity_kind,text) FROM PUBLIC;

CREATE OR REPLACE FUNCTION create_entity_with_profile(p_type public.authz_entity_type, p_parent uuid, p_handle text, p_display_name text, p_tagline text DEFAULT NULL, p_description text DEFAULT NULL, p_created_by uuid DEFAULT NULL, p_doc_type public.authz_entity_kind DEFAULT NULL, p_id uuid DEFAULT NULL, p_detail jsonb DEFAULT NULL, p_created_at timestamptz DEFAULT now())
RETURNS uuid LANGUAGE plpgsql SECURITY INVOKER SET search_path=pg_catalog,public,pg_temp AS $$
DECLARE v_id uuid := COALESCE(p_id,uuidv7()); detail_table text; detail_columns text; detail_value jsonb;
BEGIN
  LOOP -- a minted handle that a concurrent creation committed after this mint read it is minted again, not refused
    INSERT INTO entity(id,entity_type,parent_id,handle,created_by,created_at)
      VALUES(v_id,p_type,p_parent,mint_entity_handle(p_type,p_parent,p_display_name,
        CASE WHEN p_detail IS NULL THEN p_doc_type ELSE (p_detail->>'doc_type')::public.authz_entity_kind END,p_handle),
        p_created_by,p_created_at) ON CONFLICT (entity_type,parent_id,handle) WHERE handle IS NOT NULL DO NOTHING;
    EXIT WHEN FOUND; IF p_handle IS NOT NULL THEN RAISE unique_violation USING CONSTRAINT='uq_entity_handle', TABLE='entity'; END IF; END LOOP;
  -- entity creation writes its fact rows from the fact_type defaults.
  INSERT INTO entity_fact(entity_id,entity_type,fact_id,machine,value)
    SELECT v_id,p_type,f.fact_id,f.machine,f.default_value FROM fact_type f
    WHERE f.entity_type=p_type AND NOT (f.default_value IS NULL);
  INSERT INTO profile (entity_id, entity_type, display_name, tagline, description) SELECT v_id, p_type, p_display_name, p_tagline, p_description
  FROM entity_type_config WHERE entity_type = p_type AND (requires_profile OR num_nonnulls(p_display_name, p_tagline, p_description) > 0);
  -- an entity of a type with a default bucket gets its own bucket,
  -- its limits copied from that default.
  INSERT INTO storage_bucket(entity_id,allowed_mime,max_file_size)
    SELECT v_id,c.default_allowed_mime,(c.options#>>'{storage,default_bucket,max_file_size}')::bigint
    FROM entity_type_config c WHERE c.entity_type=p_type AND c.options#>'{storage,default_bucket}' IS NOT NULL;
  IF p_detail IS NOT NULL THEN
    SELECT c.specialization_table INTO STRICT detail_table FROM entity_type_config c WHERE c.entity_type=p_type;
    IF detail_table IS NOT NULL THEN
      detail_value:=p_detail||jsonb_build_object('id',v_id,'entity_type',p_type);
      SELECT string_agg(quote_ident(key),',' ORDER BY key) INTO detail_columns FROM jsonb_object_keys(detail_value) key;
      EXECUTE format('INSERT INTO public.%1$I (%2$s) SELECT %2$s FROM jsonb_populate_record(NULL::public.%1$I,$1)',
        detail_table,detail_columns) USING detail_value;
    END IF;
  END IF;
  RETURN v_id;
END $$;
REVOKE ALL ON FUNCTION create_entity_with_profile(public.authz_entity_type,uuid,text,text,text,text,uuid,public.authz_entity_kind,uuid,jsonb,timestamptz) FROM PUBLIC;

-- Retained callers must enter the complete typed prelude
-- precedes any identity/email lock use. This function never acquires late keys.

-- user + profile + bucket + account + owner credentials; profile readability is the TYPE-LEVEL audience rule (audience type-rule, seed below), never per-user audience rows
-- p_created_by records the creating actor (the core service actor for bootstrap users);
-- NULL = sign-up, the user creates itself.
CREATE OR REPLACE FUNCTION create_user_graph(p_handle text, p_email text, p_first_name text, p_last_name text, p_display_name text, p_kratos_identity_id uuid DEFAULT NULL, p_id uuid DEFAULT NULL, p_account_id uuid DEFAULT NULL, p_created_by uuid DEFAULT NULL)
RETURNS jsonb LANGUAGE plpgsql AS $$
DECLARE v_user uuid := COALESCE(p_id,uuidv7()); v_account uuid; v_author uuid;
BEGIN
  -- sign-up creates the caller's own user (legacy src/services/api-rest/identity-resolve/identity-resolve.service.ts:112).
  v_author := COALESCE(p_created_by, v_user);
  v_user := create_entity_with_profile('user', platform_id(), p_handle, p_display_name, p_created_by => v_author, p_id => v_user,
    p_detail=>jsonb_build_object('email',p_email,'first_name',p_first_name,'last_name',p_last_name));
  IF p_kratos_identity_id IS NOT NULL THEN
    INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
      VALUES(v_user,'kratos',p_kratos_identity_id::text,'bound',transaction_timestamp());
  END IF;
  v_account:=create_entity_with_profile('account',v_user,NULL,p_display_name,p_created_by=>v_author,p_id=>p_account_id,p_detail=>'{}'::jsonb);
  PERFORM assign_account_base_plans(v_account, p_created_by);
  INSERT INTO credential (actor_id, role, resource_id, issued_by) VALUES (v_user, 'owner', v_user, p_created_by);
  INSERT INTO credential (actor_id, role, resource_id, issued_by) VALUES (v_user, 'owner', v_account, p_created_by), (v_user, 'admin', v_account, p_created_by);
  RETURN jsonb_build_object('user_id', v_user, 'account_id', v_account);
END $$;

-- p_creator_roles = a creating actor context is given; only then the creator becomes associate and
-- admin (legacy src/domain/community/organization/organization.service.ts:205 `if (actorContext)`); the bootstrap's
-- host organisation is created by the core service actor with no owner (db/seed/platform/bootstrap/steps.tsv step 4).
CREATE OR REPLACE FUNCTION create_organization(p_handle text,p_display_name text,p_tagline text DEFAULT NULL,p_description text DEFAULT NULL,p_legal_name text DEFAULT NULL,p_domain text DEFAULT NULL,p_website text DEFAULT NULL,p_contact_email text DEFAULT NULL,p_created_by uuid DEFAULT NULL,p_id uuid DEFAULT NULL,p_account_id uuid DEFAULT NULL,p_creator_roles boolean DEFAULT true)
RETURNS jsonb LANGUAGE plpgsql AS $$
DECLARE v_org uuid; v_account uuid;
BEGIN
  v_org := create_entity_with_profile('organization',platform_id(),p_handle,p_display_name,p_tagline,p_description,p_created_by,p_id=>p_id,
    p_detail=>jsonb_build_object('legal_name',p_legal_name,'domain',p_domain,'website',p_website,'contact_email',p_contact_email));
  v_account:=create_entity_with_profile('account',v_org,NULL,p_display_name,p_created_by=>p_created_by,p_id=>p_account_id,p_detail=>'{}'::jsonb);
  PERFORM assign_account_base_plans(v_account, p_created_by);
  INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES(v_org,'owner',v_account,p_created_by);
  IF p_creator_roles THEN
    INSERT INTO credential(actor_id,role,resource_id,issued_by)
      VALUES(p_created_by,'associate',v_org,p_created_by),(p_created_by,'admin',v_org,p_created_by),(p_created_by,'admin',v_account,p_created_by);
  END IF;
  RETURN jsonb_build_object('organization_id',v_org,'account_id',v_account);
END $$;

CREATE FUNCTION assign_creator_roles(p_resource uuid,p_actor uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE roles_ jsonb; role_ public.authz_credential_role;
BEGIN
 IF p_actor IS NULL OR authoring(p_resource) THEN RETURN; END IF;
 SELECT c.options->'creator_roles' INTO roles_ FROM entity e JOIN entity_type_config c USING(entity_type) WHERE e.id=p_resource;
 IF jsonb_typeof(roles_) IS DISTINCT FROM 'array' THEN
  RAISE EXCEPTION 'creator roles must be declared' USING ERRCODE='AKR09'; END IF;
 FOR role_ IN WITH requested AS MATERIALIZED (
   SELECT value::public.authz_credential_role AS role,ordinal FROM jsonb_array_elements_text(roles_) WITH ORDINALITY r(value,ordinal)
 ) SELECT r.role FROM requested r JOIN public.authz_credential_role_selection(ARRAY(
   SELECT ROW(p_resource,q.role,ROW('exact',a.entity_type)::public.authz_actor_selector)::public.authz_credential_role_key
   FROM entity a CROSS JOIN requested q WHERE a.id=p_actor
 ),false) k ON (k.demand).role::public.authz_relation=r.role::public.authz_relation ORDER BY r.ordinal LOOP
  INSERT INTO credential(actor_id,role,resource_id,issued_by) VALUES(p_actor,role_,p_resource,p_actor);
 END LOOP;
END $$;

-- space + profile + bucket (+ hosting at L0 + declared creator roles); the blueprint (flow, sections, defaults) is applied by the
-- factory on top — EVERY space has its own storage_bucket (bucket rule), the aggregator rolls up to the account
-- A space's switches, parent rights policy and status are entity_fact rows: the type defaults (written by
-- create_entity_with_profile) overlaid with p_facts, an object {fact name: boolean or string} the template supplies.
-- The tagline, the settings and the origin template the
-- creating template supplies; a hosted space writes space.account_id and its host entity_reference row together
-- (the sanctioned duplicate). p_creator_roles as create_organization:
-- the bootstrap's core-created space grants no creator roles.
CREATE OR REPLACE FUNCTION create_space_graph(p_parent uuid, p_handle text, p_display_name text, p_facts jsonb, p_account uuid DEFAULT NULL, p_created_by uuid DEFAULT NULL, p_id uuid DEFAULT NULL, p_tagline text DEFAULT NULL, p_settings jsonb DEFAULT '{}'::jsonb, p_origin_template uuid DEFAULT NULL, p_creator_roles boolean DEFAULT true)
RETURNS uuid LANGUAGE plpgsql AS $$
DECLARE v_id uuid;
BEGIN
  v_id := create_entity_with_profile('space', p_parent, p_handle, p_display_name, p_tagline, NULL, p_created_by, p_id=>p_id,
    p_detail=>jsonb_build_object('account_id',p_account,'settings',p_settings,'origin_template_id',p_origin_template));
  IF p_account IS NOT NULL THEN
    INSERT INTO entity_reference(owner_entity_id,target_entity_id,role) VALUES(v_id,p_account,'host');
  END IF;
  INSERT INTO entity_fact(entity_id,entity_type,fact_id,machine,value)
    SELECT v_id,'space',f.key::public.authz_fact_name,t.machine,CASE jsonb_typeof(f.value)
      WHEN 'boolean' THEN ROW('boolean',(f.value)::boolean,NULL,NULL)::public.authz_scalar
      ELSE ROW('string',NULL,NULL,f.value#>>'{}')::public.authz_scalar END
    FROM jsonb_each(COALESCE(p_facts,'{}'::jsonb)) f
    LEFT JOIN fact_type t ON t.entity_type='space' AND t.fact_id=f.key::public.authz_fact_name
    ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value;
  IF p_creator_roles THEN PERFORM assign_creator_roles(v_id,p_created_by); END IF;
  RETURN v_id;
END $$;

-- Shared portability declarations; callers still select the specialization codec explicitly.
CREATE OR REPLACE FUNCTION blueprint_clone(p_options jsonb) RETURNS boolean LANGUAGE sql IMMUTABLE AS $$
  SELECT COALESCE(p_options->>'clone'='true',false) AND COALESCE(p_options->>'internal','false')<>'true';
$$;
CREATE OR REPLACE FUNCTION blueprint_roles(p_collection text) RETURNS text[] LANGUAGE sql STABLE AS $$
  SELECT CASE p_collection
    WHEN 'files' THEN ARRAY['avatar','banner','banner_wide','card','gallery','preview','attachment']
 END;
$$;

CREATE FUNCTION public.blueprint_link_roles() RETURNS uuid[] LANGUAGE sql STABLE AS $$
 SELECT COALESCE(array_agg(id ORDER BY id),'{}'::uuid[]) FROM attribute_type
 WHERE kind='link_role' AND (link_behavior).portable
$$;
-- Called only on the four declared URI carriers. Unknown blueprint tokens are literal prose.
CREATE OR REPLACE FUNCTION blueprint_rebind(p_value jsonb,p_bindings jsonb,p_import boolean DEFAULT false,p_bucket uuid DEFAULT NULL)
RETURNS jsonb LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE token text; key_ text; replacement text; content_ text := p_value::text;
BEGIN
  IF p_import AND content_ ~ '/api/files/[0-9a-fA-F-]{36}' THEN
    RAISE EXCEPTION 'raw file locator in URI carrier' USING ERRCODE='AKB01';
  END IF;
  FOR token IN SELECT DISTINCT m[1] FROM regexp_matches(content_,
    CASE WHEN p_import THEN '(blueprint-asset://[0-9a-f]{64})'
         ELSE '(/api/files/[0-9a-fA-F-]{36})' END,'g') m LOOP
    key_:=substring(token FROM CASE WHEN p_import THEN 19 ELSE 12 END);
    replacement:=p_bindings->>(CASE WHEN p_import THEN p_bucket::text||':' ELSE '' END||key_);
    IF replacement IS NULL THEN
      IF p_import THEN CONTINUE; END IF;
      RAISE EXCEPTION 'unmapped file carrier' USING ERRCODE='AKB01';
    END IF;
    content_:=replace(content_,token,CASE WHEN p_import THEN '/api/files/' ELSE 'blueprint-asset://' END||replacement);
  END LOOP;
  RETURN content_::jsonb;
END $$;

-- One declaration for destination placement selections and immutable file URI carriers.
CREATE OR REPLACE FUNCTION blueprint_reference_paths(p_paths jsonb)
RETURNS TABLE(keys text[],kind text) LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE entry jsonb; path_ text; seen text[] := '{}';
BEGIN
  IF p_paths IS NULL THEN RETURN; END IF;
  IF jsonb_typeof(p_paths) IS DISTINCT FROM 'array' THEN
    RAISE EXCEPTION 'invalid blueprint reference_paths declaration' USING ERRCODE='AKB01';
  END IF;
  FOR entry IN SELECT value FROM jsonb_array_elements(p_paths) LOOP
    path_:=entry->>'path'; kind:=entry->>'kind';
    IF jsonb_typeof(entry) IS DISTINCT FROM 'object' OR path_ IS NULL
       OR path_ !~ '^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*$'
       OR kind IS NULL OR kind NOT IN ('id','uri','external')
       OR EXISTS(SELECT 1 FROM jsonb_object_keys(entry) k WHERE k NOT IN ('path','kind'))
       OR EXISTS(SELECT 1 FROM unnest(seen) p WHERE path_=p OR starts_with(path_,p||'.') OR starts_with(p,path_||'.')) THEN
      RAISE EXCEPTION 'invalid, overlapping or unsupported blueprint reference path' USING ERRCODE='AKB01';
    END IF;
    seen:=array_append(seen,path_); keys:=string_to_array(path_,'.'); RETURN NEXT;
  END LOOP;
END $$;
CREATE OR REPLACE FUNCTION blueprint_uri_values(p_value jsonb,p_paths jsonb)
RETURNS SETOF jsonb LANGUAGE sql IMMUTABLE AS $$
  SELECT p_value#>keys FROM blueprint_reference_paths(p_paths) WHERE kind='uri';
$$;
-- NULL bindings validates placement paths before import persistence; rebinding follows asset copy.
CREATE OR REPLACE FUNCTION blueprint_portable_value(p_value jsonb,p_paths jsonb,p_import boolean DEFAULT false,
  p_bindings jsonb DEFAULT NULL,p_bucket uuid DEFAULT NULL)
RETURNS jsonb LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE entry record; selected_ jsonb;
BEGIN
  FOR entry IN SELECT * FROM blueprint_reference_paths(p_paths) LOOP
    selected_:=p_value#>entry.keys;
    IF entry.kind='id' THEN
      IF p_import AND selected_ IS NOT NULL AND selected_ NOT IN ('null'::jsonb,'[]'::jsonb,'{}'::jsonb,'""'::jsonb) THEN
        RAISE EXCEPTION 'destination placement reference in blueprint' USING ERRCODE='AKB01';
      END IF;
      p_value:=p_value#-entry.keys;
    ELSIF selected_ IS NOT NULL AND p_bindings IS NOT NULL THEN
      p_value:=jsonb_set(p_value,entry.keys,blueprint_rebind(selected_,p_bindings,p_import,p_bucket));
    END IF;
  END LOOP;
  RETURN p_value;
END $$;

-- Explicit v1 UTF-8 bytes, independent of jsonb's object layout and session locale.
CREATE FUNCTION template_body_bytes(p_value jsonb) RETURNS bytea
LANGUAGE plpgsql IMMUTABLE STRICT AS $$
DECLARE result_ text := ''; item record; s text; c text; n integer; i integer;
BEGIN
  CASE jsonb_typeof(p_value)
  WHEN 'null' THEN result_:='null';
  WHEN 'boolean' THEN result_:=CASE WHEN p_value='true'::jsonb THEN 'true' ELSE 'false' END;
  WHEN 'number' THEN result_:=trim_scale((p_value#>>'{}')::numeric)::text;
  WHEN 'string' THEN
    s:=p_value#>>'{}'; result_:='"';
    FOR i IN 1..length(s) LOOP
      c:=substr(s,i,1); n:=ascii(c);
      result_:=result_||CASE n
        WHEN 34 THEN E'\\"' WHEN 92 THEN E'\\\\' WHEN 8 THEN E'\\b'
        WHEN 9 THEN E'\\t' WHEN 10 THEN E'\\n' WHEN 12 THEN E'\\f' WHEN 13 THEN E'\\r'
        ELSE CASE WHEN n<32 THEN E'\\u'||lpad(to_hex(n),4,'0') ELSE c END END;
    END LOOP;
    result_:=result_||'"';
  WHEN 'array' THEN
    FOR item IN SELECT value FROM jsonb_array_elements(p_value) LOOP
      result_:=result_||CASE WHEN result_='' THEN '' ELSE ',' END||convert_from(template_body_bytes(item.value),'UTF8');
    END LOOP;
    result_:='['||result_||']';
  WHEN 'object' THEN
    FOR item IN SELECT key,value FROM jsonb_each(p_value) ORDER BY convert_to(key,'UTF8') LOOP
      result_:=result_||CASE WHEN result_='' THEN '' ELSE ',' END
        ||convert_from(template_body_bytes(to_jsonb(item.key)),'UTF8')||':'
        ||convert_from(template_body_bytes(item.value),'UTF8');
    END LOOP;
    result_:='{'||result_||'}';
  END CASE;
  RETURN convert_to(result_,'UTF8');
END $$;

CREATE FUNCTION template_body_hash(p_descriptor jsonb) RETURNS text LANGUAGE plpgsql STABLE AS $$
DECLARE k template_kind; body_ jsonb; assets_ jsonb; artifact_ record; entry_ record; node_ jsonb;
  keys_ jsonb; descriptor_ jsonb; kind_id_ public.authz_entity_kind;
  node_type_ public.authz_entity_type; root_count_ integer:=0;
BEGIN
  IF jsonb_typeof(p_descriptor) IS DISTINCT FROM 'object' OR jsonb_typeof(p_descriptor->'body') IS DISTINCT FROM 'object' THEN
    RAISE EXCEPTION 'invalid template body descriptor' USING ERRCODE='AKB01';
  END IF;
  IF jsonb_typeof(p_descriptor->'kind') IS DISTINCT FROM 'string' THEN
    RAISE EXCEPTION 'invalid template body kind' USING ERRCODE='AKB01'; END IF;
  BEGIN kind_id_:=(p_descriptor->>'kind')::public.authz_entity_kind;
  EXCEPTION WHEN invalid_text_representation THEN
    RAISE EXCEPTION 'unknown template body kind' USING ERRCODE='AKB01'; END;
  SELECT * INTO k FROM template_kind WHERE kind=kind_id_;
  IF NOT FOUND THEN RAISE EXCEPTION 'unknown template body kind' USING ERRCODE='AKB01'; END IF;
  body_:=p_descriptor->'body';
  IF k.body_root_type IS NOT NULL THEN
    IF (p_descriptor-ARRAY['kind','body'])<>'{}'::jsonb OR body_->'v' IS DISTINCT FROM '1'::jsonb
      OR jsonb_typeof(body_->'nodes') IS DISTINCT FROM 'array'
      OR jsonb_typeof(body_->'artifacts') IS DISTINCT FROM 'object'
      OR (body_-ARRAY['v','root','nodes','choiceSets','labels','references','links','defaults','files','assets','artifacts','bindings'])<>'{}'::jsonb THEN
      RAISE EXCEPTION 'invalid structural body descriptor' USING ERRCODE='AKB01';
    END IF;
    FOR node_ IN SELECT value FROM jsonb_array_elements(body_->'nodes') LOOP
      IF jsonb_typeof(node_->'type') IS DISTINCT FROM 'string' THEN
        RAISE EXCEPTION 'invalid template node type' USING ERRCODE='AKB01'; END IF;
      BEGIN node_type_:=(node_->>'type')::public.authz_entity_type;
      EXCEPTION WHEN invalid_text_representation THEN
        RAISE EXCEPTION 'unknown template node type' USING ERRCODE='AKB01'; END;
      IF node_->>'key'=body_->>'root' AND node_type_=k.body_root_type THEN
        root_count_:=root_count_+1;
      END IF;
    END LOOP;
    IF root_count_<>1 THEN
      RAISE EXCEPTION 'template root kind mismatch' USING ERRCODE='AKB01';
    END IF;
    PERFORM blueprint_document_keys(body_);
    assets_:=body_->'assets';
    FOR artifact_ IN SELECT * FROM jsonb_each(body_->'artifacts') LOOP
      SELECT value INTO node_ FROM jsonb_array_elements(body_->'nodes') WHERE value->>'key'=artifact_.key;
      IF jsonb_typeof(artifact_.value) IS DISTINCT FROM 'object'
        OR NOT artifact_.value ?& ARRAY['asset','engine','format','format_version','assets']
        OR (artifact_.value-ARRAY['asset','engine','format','format_version','assets'])<>'{}'::jsonb
        OR artifact_.value->>'engine' IS DISTINCT FROM node_#>>'{data,engine}'
        OR NOT artifact_format_valid(artifact_.value)
        OR jsonb_typeof(artifact_.value->'assets') IS DISTINCT FROM 'array'
        OR NOT COALESCE(assets_ ? (artifact_.value->>'asset'),false) THEN
        RAISE EXCEPTION 'invalid captured artifact' USING ERRCODE='AKB01';
      END IF;
      IF EXISTS(SELECT 1 FROM jsonb_array_elements(artifact_.value->'assets') a
        WHERE jsonb_typeof(a)<>'string' OR NOT assets_ ? (a#>>'{}')) THEN
        RAISE EXCEPTION 'uncaptured embedded asset' USING ERRCODE='AKB01';
      END IF;
      SELECT COALESCE(jsonb_agg(d ORDER BY convert_to(d,'UTF8')),'[]') INTO keys_
        FROM (SELECT DISTINCT value AS d FROM jsonb_array_elements_text(artifact_.value->'assets')) x;
      body_:=jsonb_set(body_,ARRAY['artifacts',artifact_.key,'assets'],keys_);
    END LOOP;
    IF EXISTS(SELECT 1 FROM jsonb_array_elements(body_->'files') x WHERE NOT COALESCE(assets_ ? (x->>'asset'),false))
      OR EXISTS(SELECT 1 FROM jsonb_array_elements(body_->'links') x WHERE x->>'asset' IS NOT NULL AND NOT assets_ ? (x->>'asset')) THEN
      RAISE EXCEPTION 'uncaptured referenced asset' USING ERRCODE='AKB01';
    END IF;
    descriptor_:=jsonb_build_object('kind',k.kind,'body',body_-'bindings');
  ELSE
    IF (p_descriptor-ARRAY['kind','body','assets'])<>'{}'::jsonb
      OR body_->>'type' IS DISTINCT FROM COALESCE(k.section_name,k.choice_set_name)
      OR (k.section_name IS NOT NULL AND (NOT body_ ? 'value' OR (body_-ARRAY['type','value'])<>'{}'::jsonb))
      OR (k.choice_set_name IS NOT NULL AND (NOT body_ ?& ARRAY['type','name','settings','values']
        OR (body_-ARRAY['type','name','settings','values'])<>'{}'::jsonb
        OR jsonb_typeof(body_->'values') IS DISTINCT FROM 'array')) THEN
      RAISE EXCEPTION 'invalid section or choice_set descriptor' USING ERRCODE='AKB01';
    END IF;
    assets_:=p_descriptor->'assets'; descriptor_:=p_descriptor;
  END IF;
  IF jsonb_typeof(assets_) IS DISTINCT FROM 'object' THEN
    RAISE EXCEPTION 'body asset manifest required' USING ERRCODE='AKB01';
  END IF;
  FOR entry_ IN SELECT * FROM jsonb_each(assets_) LOOP
    IF entry_.key !~ '^[0-9a-f]{64}$' OR jsonb_typeof(entry_.value) IS DISTINCT FROM 'object'
      OR entry_.value->>'digest' IS DISTINCT FROM entry_.key
      OR (entry_.value-ARRAY['digest','size'])<>'{}'::jsonb
      OR jsonb_typeof(entry_.value->'size') IS DISTINCT FROM 'number'
      OR COALESCE(entry_.value->>'size','') !~ '^(0|[1-9][0-9]*)([.]0+)?$' THEN
      RAISE EXCEPTION 'invalid body asset manifest entry' USING ERRCODE='AKB01';
    END IF;
  END LOOP;
  -- Descriptor identity, not byte verification: file content digests remain verbatim.
  RETURN encode(sha256(convert_to(E'alkemio-template-body-v1\n','UTF8')||template_body_bytes(descriptor_)),'hex');
END $$;


-- Typed frozen actor facts are soft references: retained UUIDs survive erasure, display facts do not.
CREATE OR REPLACE FUNCTION payload_actor_refs(p_payload jsonb) RETURNS uuid[] LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE v_refs uuid[] := '{}'; v_group text; v_value jsonb; v_actor uuid; v_key text;
BEGIN
  IF jsonb_typeof(p_payload) IS DISTINCT FROM 'object'
     OR (p_payload ? 'refs' AND jsonb_typeof(p_payload->'refs') IS DISTINCT FROM 'object')
     OR (p_payload ? 'actor_facts' AND jsonb_typeof(p_payload->'actor_facts') IS DISTINCT FROM 'object') THEN
    RAISE EXCEPTION 'invalid typed actor facts' USING ERRCODE = 'AKE01';
  END IF;
  FOREACH v_group IN ARRAY ARRAY['actors','subjects'] LOOP
    IF p_payload->'refs' ? v_group THEN
      IF jsonb_typeof(p_payload->'refs'->v_group) IS DISTINCT FROM 'array' THEN
        RAISE EXCEPTION 'invalid typed references' USING ERRCODE = 'AKE01';
      END IF;
      FOR v_value IN SELECT value FROM jsonb_array_elements(p_payload->'refs'->v_group) LOOP
        IF jsonb_typeof(v_value) IS DISTINCT FROM 'string' THEN
          RAISE EXCEPTION 'reference must be a UUID string' USING ERRCODE = 'AKE01';
        END IF;
        v_actor := (v_value #>> '{}')::uuid;
        IF to_jsonb(v_actor::text) <> v_value THEN
          RAISE EXCEPTION 'reference must be a canonical UUID' USING ERRCODE = 'AKE01';
        END IF;
        IF v_group = 'actors' THEN v_refs := array_append(v_refs, v_actor); END IF;
      END LOOP;
    END IF;
  END LOOP;
  FOR v_key, v_value IN SELECT key, value FROM jsonb_each(COALESCE(p_payload->'actor_facts','{}')) LOOP
    IF NOT (v_key = ANY(v_refs::text[])) OR jsonb_typeof(v_value) IS DISTINCT FROM 'object' THEN
      RAISE EXCEPTION 'actor facts require a typed actor reference and object' USING ERRCODE = 'AKE01';
    END IF;
  END LOOP;
  RETURN v_refs;
EXCEPTION WHEN invalid_text_representation THEN
  RAISE EXCEPTION 'invalid reference UUID' USING ERRCODE = 'AKE01';
END $$;


-- Trusted attribution, the same boundary as an explicit p_actor; DB credentials can forge it.
-- Context is local to the transaction. This helper takes NO locks: the caller must next
-- lock the whole actor union once, before scope/bucket/rows (never A then B vs B then A).
CREATE FUNCTION set_write_actor(p_actor uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE previous text := nullif(current_setting('app.actor',true),'');
BEGIN
  IF current_setting('transaction_isolation')<>'read committed' OR p_actor IS NULL
     OR NOT EXISTS(SELECT 1 FROM entity e JOIN entity_type_config c USING(entity_type)
                   WHERE e.id=p_actor AND c.is_actor) THEN
    RAISE EXCEPTION 'write actor requires a live actor and READ COMMITTED' USING ERRCODE='AKF05';
  END IF;
  IF previous IS NOT NULL AND previous IS DISTINCT FROM p_actor::text THEN
    RAISE EXCEPTION 'write actor cannot change within a transaction' USING ERRCODE='AKF05';
  END IF;
  PERFORM set_config('app.actor',p_actor::text,true);
END $$;


-- Transport carriers are declared once; placement ids are not external references.


-- Discovery is not template admission: State/Ready/export are repeated under the complete prelude.


CREATE OR REPLACE FUNCTION redact_actor_facts(p_payload jsonb) RETURNS jsonb LANGUAGE plpgsql AS $$
DECLARE v_actor uuid; v_refs uuid[];
BEGIN
  v_refs := payload_actor_refs(p_payload);
  FOREACH v_actor IN ARRAY v_refs LOOP
    IF NOT EXISTS (SELECT 1 FROM entity e JOIN entity_type_config c ON c.entity_type = e.entity_type
        WHERE e.id = v_actor AND c.is_actor AND NOT c.options ? 'parked_from') THEN
      p_payload := p_payload #- ARRAY['actor_facts', v_actor::text];
    END IF;
  END LOOP;
  RETURN p_payload;
END $$;

CREATE OR REPLACE FUNCTION trg_frozen_actor_facts() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE v_refs uuid[]; v_recipient uuid;
BEGIN
  IF TG_OP = 'UPDATE' THEN
    IF to_jsonb(NEW)->'recipient_id' IS DISTINCT FROM to_jsonb(OLD)->'recipient_id' THEN
      RAISE EXCEPTION 'notification recipient is immutable' USING ERRCODE = 'AKE03';
    END IF;
    IF NEW.payload IS NOT DISTINCT FROM OLD.payload THEN RETURN NEW; END IF;
    -- Only whole actor-fact removal is legal. No actor lock: scrub already holds its actor's lock,
    -- and taking another row actor's lock here would invert concurrent erasures' lock order.
    IF (NEW.payload - 'actor_facts') IS DISTINCT FROM (OLD.payload - 'actor_facts')
       OR jsonb_typeof(NEW.payload->'actor_facts') IS DISTINCT FROM 'object'
       OR EXISTS (SELECT 1 FROM jsonb_each(NEW.payload->'actor_facts') f
                  WHERE f.value IS DISTINCT FROM OLD.payload->'actor_facts'->f.key) THEN
      RAISE EXCEPTION 'frozen payload permits actor-fact removal only' USING ERRCODE = 'AKE03';
    END IF;
    RETURN NEW;
  END IF;
  v_refs := payload_actor_refs(NEW.payload);
  v_recipient := (to_jsonb(NEW)->>'recipient_id')::uuid;
  IF redact_actor_facts(NEW.payload) IS DISTINCT FROM NEW.payload THEN
    RAISE EXCEPTION 'erased actor facts must be redacted before insertion' USING ERRCODE = 'AKE02';
  END IF;
  IF v_recipient IS NOT NULL AND NOT EXISTS (SELECT 1 FROM entity e JOIN entity_type_config c ON c.entity_type=e.entity_type
      WHERE e.id=v_recipient AND c.is_actor AND NOT c.options ? 'parked_from') THEN
    RAISE EXCEPTION 'notification recipient no longer exists' USING ERRCODE = 'AKE02';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER outbox_actor_facts BEFORE INSERT OR UPDATE OF payload ON outbox FOR EACH ROW EXECUTE FUNCTION trg_frozen_actor_facts();
CREATE TRIGGER activity_actor_facts BEFORE INSERT OR UPDATE OF payload ON activity FOR EACH ROW EXECUTE FUNCTION trg_frozen_actor_facts();
CREATE TRIGGER notification_actor_facts BEFORE INSERT OR UPDATE ON notification FOR EACH ROW EXECUTE FUNCTION trg_frozen_actor_facts();


CREATE OR REPLACE FUNCTION create_guest_graph(p_display_name text, p_session_ref text, p_expires_at timestamptz) RETURNS uuid LANGUAGE plpgsql AS $$
DECLARE v_id uuid;
BEGIN
  v_id:=uuidv7();
  PERFORM create_entity_with_profile('guest',platform_id(),NULL,p_display_name,p_created_by=>v_id,p_id=>v_id,
    p_detail=>jsonb_build_object('session_ref',p_session_ref,'display_name',p_display_name,'expires_at',p_expires_at));
  RETURN v_id;
END $$;


-- The core service parks expired guests with no grants or authorship after retention.

-- ----------------------------------------------------------------------------
-- 15. SEED — platform root, audiences, rule tables
-- ----------------------------------------------------------------------------


-- The existing message state/content/locator/dedupe/pair producers supply
-- their full bigint identity. Their extra keys precede scopes, as before.


-- TRUNCATE bypasses row invariants, including checks anchored on the entity spine.
-- Protect the conservative catalog-derived set: row-trigger tables plus specialization
-- targets. Additions are mechanical; no per-table error codes or trigger arguments.
CREATE FUNCTION reject_truncate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 RAISE EXCEPTION 'cannot truncate a structurally protected table' USING ERRCODE='AKH07';
END $$;


CREATE TABLE message_budget_usage (
  budget_id text NOT NULL,
  scope_id uuid NOT NULL, -- pseudonymous actor/resource identity; erasure must not reset a live budget
  window_start timestamptz NOT NULL,
  used bigint NOT NULL CHECK (used>=0),
  last_claim_at timestamptz, -- interval claims only; fixed epochs remain NULL
  PRIMARY KEY(budget_id,scope_id) -- one row per budget and scope; a new window restarts the count in place (#412)
);

-- Stable across invitation replacement; no recipient address is persisted in usage.

-- Call after both advisory unions, before intent row locks. p_units is computed by
-- the intent from admitted recipients, never trusted client input or channel count.
-- Unknown kind/config = AKQ02; exhausted budget = AKQ01. No exemption source exists.


-- Provider key encoding is length-delimited so purpose/destination strings cannot collide.

-- Session-independent retained source lookup: no fallback to broker text after source erasure.

-- New guards are protected from TRUNCATE just like the pre-existing structural tables.
CREATE TRIGGER notification_delivery_no_truncate BEFORE TRUNCATE ON notification_delivery FOR EACH STATEMENT EXECUTE FUNCTION reject_truncate();


ALTER TABLE attribute_type ADD CONSTRAINT ck_attribute_schema_target
 CHECK (kind<>'outbox' OR governs='payload');


-- The reference names one attribute path; its canonical schema supplies the absent-value default.


-- Legacy organization lead and organization-role invitations reserve capacity; user space invitations do not.


-- Capability-only credentials declare roster_source=false; other independent sources remain candidates.
-- Candidate discovery follows the marker sources; current verdicts still decide membership.


CREATE FUNCTION trg_message_wake() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 -- Room hints, or the owner's for a private row (S17), reach listeners only on commit.
 PERFORM pg_notify('native_stream',COALESCE(NEW.owner_actor_id,NEW.scope_id)::text);
 RETURN NULL;
END $$;
CREATE TRIGGER message_wake AFTER INSERT ON message FOR EACH ROW EXECUTE FUNCTION trg_message_wake();

CREATE FUNCTION trg_message_identity() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE scrub_ uuid; redaction_ uuid; permitted_ boolean;
BEGIN
 IF (to_jsonb(NEW)-ARRAY['payload','media_file_id','media_locator_id'])
    IS DISTINCT FROM (to_jsonb(OLD)-ARRAY['payload','media_file_id','media_locator_id']) THEN
  RAISE EXCEPTION 'message headers are immutable' USING ERRCODE='AKX02'; END IF;
 IF NEW.payload IS DISTINCT FROM OLD.payload THEN
  scrub_:=nullif(current_setting('app.message_scrub_actor',true),'')::uuid;
  redaction_:=nullif(current_setting('app.message_scrub_redaction',true),'')::uuid;
  permitted_:=NEW.payload=jsonb_build_object('refs',OLD.payload->'refs') AND (
   (scrub_ IS NOT NULL AND OLD.sender_id=scrub_ AND EXISTS(SELECT 1 FROM attribute_type
     WHERE id=OLD.kind_id AND options->>'channel'='timeline'))
   OR EXISTS(SELECT 1 FROM message r CROSS JOIN LATERAL message_redaction_targets(r.relation_id) target
     WHERE r.id=redaction_ AND r.relation_kind='redaction' AND r.tx=pg_current_xact_id_if_assigned()
      AND target.id=OLD.id));
  IF NOT permitted_ THEN
   RAISE EXCEPTION 'message payload changes require the declared scrub path' USING ERRCODE='AKX02';
  END IF;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER message_identity BEFORE UPDATE ON message FOR EACH ROW EXECUTE FUNCTION trg_message_identity();
CREATE TRIGGER message_no_truncate BEFORE TRUNCATE ON message FOR EACH STATEMENT EXECUTE FUNCTION reject_truncate();


CREATE FUNCTION message_content_root(p_message uuid) RETURNS uuid LANGUAGE sql STABLE AS $$
 SELECT CASE WHEN relation_kind='replace' THEN relation_id ELSE id END FROM message WHERE id=p_message
$$;
CREATE FUNCTION message_redaction_targets(p_message uuid) RETURNS TABLE(id uuid) LANGUAGE sql STABLE AS $$
 SELECT id FROM message WHERE id=p_message OR (relation_kind='replace' AND relation_id=p_message)
$$;
CREATE FUNCTION message_redacted(p_message uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM message r WHERE r.relation_kind='redaction'
  AND r.relation_id IN(p_message,message_content_root(p_message)))
$$;


CREATE FUNCTION conversation_pair(p_first uuid,p_second uuid) RETURNS text LANGUAGE plpgsql IMMUTABLE AS $$
BEGIN
 IF p_first IS NULL OR p_second IS NULL OR p_first=p_second THEN
  RAISE EXCEPTION 'direct pair requires two distinct actors' USING ERRCODE='AKX02'; END IF;
 RETURN least(p_first,p_second)::text||':'||greatest(p_first,p_second)::text;
END $$;
CREATE FUNCTION trg_contact_setting_declaration() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.options ? 'contact' AND NOT EXISTS(SELECT 1 FROM attribute_type
  WHERE namespace||'.'||name=NEW.options#>>'{contact,setting}') THEN
  RAISE EXCEPTION 'contact setting declaration is missing' USING ERRCODE='AKX02'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER contact_setting_declaration BEFORE INSERT OR UPDATE ON entity_type_config
 FOR EACH ROW EXECUTE FUNCTION trg_contact_setting_declaration();

CREATE FUNCTION trg_room_pair() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE pair_ uuid[];
BEGIN
 IF TG_OP='UPDATE' AND (NEW.kind,NEW.pair_key) IS DISTINCT FROM (OLD.kind,OLD.pair_key) THEN
  RAISE EXCEPTION 'conversation pair and mode are immutable' USING ERRCODE='AKX02'; END IF;
 IF NEW.kind='direct' THEN
  pair_:=string_to_array(NEW.pair_key,':')::uuid[];
  IF cardinality(pair_) IS DISTINCT FROM 2 OR NEW.pair_key IS DISTINCT FROM conversation_pair(pair_[1],pair_[2]) THEN
   RAISE EXCEPTION 'direct room requires canonical pair' USING ERRCODE='AKX02'; END IF;
 ELSIF NEW.pair_key IS NOT NULL THEN RAISE EXCEPTION 'pair belongs only to direct room' USING ERRCODE='AKX02'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER room_pair BEFORE INSERT OR UPDATE OF kind,pair_key ON room FOR EACH ROW EXECUTE FUNCTION trg_room_pair();



-- Compile projection expressions once. No catalogue or descriptor read occurs in the row trigger.

CREATE FUNCTION trg_message_redact() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE previous_ text;
BEGIN
 IF NEW.relation_kind IS DISTINCT FROM 'redaction' THEN RETURN NULL; END IF;
 previous_:=current_setting('app.message_scrub_redaction',true);
 PERFORM set_config('app.message_scrub_redaction',NEW.id::text,true);
 UPDATE message SET payload=jsonb_build_object('refs',payload->'refs')
  WHERE id IN(SELECT id FROM message_redaction_targets(NEW.relation_id));
 PERFORM set_config('app.message_scrub_redaction',COALESCE(previous_,''),true);
 RETURN NULL;
END $$;
CREATE TRIGGER message_redact AFTER INSERT ON message FOR EACH ROW EXECUTE FUNCTION trg_message_redact();

CREATE OR REPLACE FUNCTION trg_parked_actor_snapshot() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE source_ public.authz_entity_type; table_ text; snapshot_ jsonb; handle_ text; verifier_ uuid;
BEGIN
  IF TG_OP='UPDATE' THEN
    IF NEW.id<>OLD.id OR NEW.parked_from<>OLD.parked_from OR OLD.mode<>'kept' OR NEW.mode<>'scrub' THEN
      RAISE EXCEPTION 'parking snapshot is immutable except kept to scrub' USING ERRCODE='AKE05';
    END IF;
  ELSE
    SELECT e.entity_type,c.specialization_table,e.handle INTO source_,table_,handle_
      FROM entity e JOIN entity_type_config c ON c.entity_type=e.entity_type WHERE e.id=NEW.id;
    IF NEW.parked_from IS DISTINCT FROM source_ OR NOT COALESCE((SELECT options->'parked_from' ? source_::text
      FROM entity_type_config WHERE entity_type='parked_actor'),false) THEN
      RAISE EXCEPTION 'parking source is not declared' USING ERRCODE='AKE05';
    END IF;
    IF NEW.mode='kept' THEN
      EXECUTE format('SELECT to_jsonb(s) FROM %I s WHERE id=$1',table_) INTO snapshot_ USING NEW.id;
      verifier_:=(snapshot_->>'verified_by')::uuid;
      IF NEW.retained IS DISTINCT FROM ((snapshot_-ARRAY['id','verified_by'])||jsonb_build_object('handle',handle_))
        OR NEW.verified_by IS DISTINCT FROM verifier_ THEN
        RAISE EXCEPTION 'retained data must be the source specialization snapshot' USING ERRCODE='AKE05';
      END IF;
    END IF;
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER parked_actor_snapshot BEFORE INSERT OR UPDATE ON parked_actor
  FOR EACH ROW EXECUTE FUNCTION trg_parked_actor_snapshot();

CREATE FUNCTION trg_parking_shape() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE actor_ uuid; parked_ parked_actor; table_ text; live_ boolean;
BEGIN
  FOR actor_ IN SELECT DISTINCT v.id FROM (VALUES
    ((to_jsonb(NEW)->>'id')::uuid), ((to_jsonb(OLD)->>'id')::uuid),
    ((to_jsonb(NEW)->>'entity_id')::uuid), ((to_jsonb(OLD)->>'entity_id')::uuid),
    ((to_jsonb(NEW)->>'actor_id')::uuid), ((to_jsonb(OLD)->>'actor_id')::uuid),
    ((to_jsonb(NEW)->>'resource_id')::uuid), ((to_jsonb(OLD)->>'resource_id')::uuid)) v(id)
    WHERE v.id IS NOT NULL ORDER BY v.id LOOP
  SELECT * INTO parked_ FROM parked_actor WHERE id=actor_;
  IF NOT FOUND THEN
    IF EXISTS(SELECT 1 FROM entity WHERE id=actor_ AND entity_type='parked_actor') THEN
      RAISE EXCEPTION 'parked entity requires its parking record' USING ERRCODE='AKE05';
    END IF;
    CONTINUE;
  END IF;
  SELECT specialization_table INTO table_ FROM entity_type_config WHERE entity_type=parked_.parked_from;
  EXECUTE format('SELECT EXISTS(SELECT 1 FROM %I WHERE id=$1)',table_) INTO live_ USING actor_;
  IF live_ OR NOT EXISTS(SELECT 1 FROM entity WHERE id=actor_ AND entity_type='parked_actor')
    OR EXISTS(SELECT 1 FROM credential WHERE actor_id=actor_ OR resource_id=actor_)
    OR EXISTS(SELECT 1 FROM api_key WHERE actor_id=actor_)
    OR EXISTS(SELECT 1 FROM label WHERE actor_id=actor_)
    OR EXISTS(SELECT 1 FROM entity_actor_attribute a JOIN attribute_type t ON t.id=a.attribute_type_id
      WHERE (a.entity_id=actor_ OR a.actor_id=actor_) AND
        (t.options#>'{parking,retain}' IS DISTINCT FROM 'true'::jsonb
          OR (a.value @> (t.options#>'{parking,patch}')) IS DISTINCT FROM true)) THEN
    RAISE EXCEPTION 'parking must remove the live specialization and actor grants' USING ERRCODE='AKE05';
  END IF;
  END LOOP;
  RETURN NULL;
END $$;
-- credential_holders refuses grants to parked actors. These shape checks refuse credentials left behind by parking.
CREATE CONSTRAINT TRIGGER parked_actor_shape AFTER INSERT OR UPDATE OR DELETE ON parked_actor
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION trg_parking_shape();
CREATE CONSTRAINT TRIGGER entity_parking_shape AFTER UPDATE OF entity_type ON entity
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION trg_parking_shape();
CREATE CONSTRAINT TRIGGER user_parking_shape AFTER INSERT OR DELETE ON "user"
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION trg_parking_shape();
CREATE CONSTRAINT TRIGGER organization_parking_shape AFTER INSERT OR DELETE ON organization
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION trg_parking_shape();
CREATE CONSTRAINT TRIGGER guest_parking_shape AFTER INSERT OR DELETE ON guest
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION trg_parking_shape();

CREATE CONSTRAINT TRIGGER actor_state_parking_shape AFTER INSERT OR UPDATE ON entity_actor_attribute
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION trg_parking_shape();

CREATE FUNCTION trg_parking_restore() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE parked_ parked_actor; row_ jsonb:=to_jsonb(NEW);
BEGIN
  SELECT p.* INTO parked_ FROM parked_actor p JOIN entity_type_config c ON c.entity_type=p.parked_from
    WHERE p.id=NEW.id AND c.specialization_table=TG_TABLE_NAME;
  IF FOUND AND (parked_.mode<>'kept'
    OR row_-ARRAY['id','verified_by'] IS DISTINCT FROM parked_.retained-'handle'
    OR (row_->>'verified_by')::uuid IS DISTINCT FROM parked_.verified_by) THEN
    RAISE EXCEPTION 'restore must recreate the retained specialization' USING ERRCODE='AKE05';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER user_parking_restore BEFORE INSERT ON "user" FOR EACH ROW EXECUTE FUNCTION trg_parking_restore();
CREATE TRIGGER organization_parking_restore BEFORE INSERT ON organization FOR EACH ROW EXECUTE FUNCTION trg_parking_restore();


-- Shared duration authority for the touch path and declared retirement eligibility.


-- One observation for declared event-time fields; no activity selection or extra locks.
CREATE FUNCTION outbox_fact_observation(p_subject uuid) RETURNS jsonb LANGUAGE sql STABLE AS $$
 WITH subject AS (SELECT e.*,p.entity_type AS parent_type FROM entity e LEFT JOIN entity p ON p.id=e.parent_id WHERE e.id=p_subject),
 place AS (SELECT s.*,entity_space(s.id) AS scope_id,entity_space(s.parent_id) AS parent_scope_id,
  (SELECT a.id FROM entity_ancestors(s.id) a WHERE a.entity_type='space' ORDER BY a.depth DESC LIMIT 1) AS root_id,
  (SELECT a.id FROM entity_ancestors(s.parent_id) a WHERE a.entity_type='space' ORDER BY a.depth DESC LIMIT 1) AS parent_root_id,
  (SELECT a.id FROM entity_ancestors(s.id) a WHERE a.entity_type='post' ORDER BY a.depth LIMIT 1) AS post_id,
  -- the entity type holding the furthest post ancestor-or-self (space, knowledge_base, template, ...)
  (SELECT holder.entity_type FROM entity_ancestors(s.id) a JOIN entity furthest ON furthest.id=a.id
    JOIN entity holder ON holder.id=furthest.parent_id
    WHERE a.entity_type='post' ORDER BY a.depth DESC LIMIT 1) AS parent_set_kind FROM subject s)
 SELECT jsonb_strip_nulls(jsonb_build_object(
  'subject_id',s.id,'parent_id',s.parent_id,'resource_type',s.entity_type,'parent_type',s.parent_type,
  'authoring',s.authoring_scope_id IS NOT NULL,'scope_id',s.scope_id,'root_space_id',s.root_id,
  'parent_scope_id',s.parent_scope_id,'parent_root_space_id',s.parent_root_id,
  'parent_set_kind',s.parent_set_kind,
  'post_kind',post_.content_kind,'post_status',(post_draft.value).string_value,
  'parent_visibility',(parent_draft.value).string_value, -- the draft_filter fact
  'attribution',jsonb_strip_nulls(jsonb_build_object('effective',bound_actor(),
    'initiator',CASE WHEN bound_requester()<>bound_actor() THEN bound_requester() END)),
  'refs',jsonb_build_object('actors',(SELECT jsonb_agg(DISTINCT x ORDER BY x) FROM unnest(ARRAY[bound_actor(),bound_requester()]) x),
    'subjects',(SELECT jsonb_agg(DISTINCT x ORDER BY x) FROM unnest(ARRAY[s.id,s.parent_id,s.scope_id,s.root_id]) x WHERE x IS NOT NULL))))
 FROM place s
 LEFT JOIN post post_ ON post_.id=s.post_id LEFT JOIN entity post_entity ON post_entity.id=post_.id
 LEFT JOIN entity_fact post_draft ON post_draft.entity_id=post_.id AND post_draft.fact_id='draft_filter'
 LEFT JOIN post parent_post ON parent_post.id=post_entity.parent_id
 LEFT JOIN entity_fact parent_draft ON parent_draft.entity_id=parent_post.id AND parent_draft.fact_id='draft_filter'
$$;

-- AKV04 is an event-fact invariant error: abort the enclosing writer transaction.
CREATE FUNCTION outbox_event_facts(p_kind text,p_subject uuid,p_payload jsonb,p_authoring boolean DEFAULT NULL) RETURNS jsonb LANGUAGE plpgsql STABLE AS $$
DECLARE fields_ jsonb; observed_ jsonb; field_ record; value_ jsonb; result_ jsonb:=p_payload;
BEGIN
 SELECT options#>'{producer,fact_fields}' INTO fields_ FROM attribute_type WHERE kind='outbox' AND namespace||'.'||name=p_kind;
 IF jsonb_typeof(p_payload) IS DISTINCT FROM 'object' THEN
  RAISE EXCEPTION 'event_fact_payload_invalid' USING ERRCODE='AKV04'; END IF;
 IF fields_ IS NULL THEN RETURN jsonb_set(p_payload,'{authoring}',to_jsonb(COALESCE(p_authoring,authoring(p_subject))),true); END IF;
 observed_:=outbox_fact_observation(p_subject);
 IF observed_ IS NULL OR jsonb_typeof(fields_) IS DISTINCT FROM 'object' THEN
  RAISE EXCEPTION 'event_fact_observation_missing' USING ERRCODE='AKV04'; END IF;
 FOR field_ IN SELECT key,value FROM jsonb_each(fields_) LOOP
  -- Always remove caller values, including in inapplicable domain variants.
  result_:=result_-field_.key;
  IF NOT field_.value ? 'when' OR observed_ @> (field_.value->'when') THEN
   value_:=observed_->(field_.value->>'source');
   IF value_ IS NULL OR value_='null'::jsonb THEN
    RAISE EXCEPTION 'event_fact_required_missing: %',field_.key USING ERRCODE='AKV04'; END IF;
   result_:=jsonb_set(result_,ARRAY[field_.key],value_,true);
  END IF;
 END LOOP;
 RETURN result_;
END $$;

-- Source routing is structural and intent-scoped; it never evaluates feed selection.
CREATE FUNCTION activity_producer_routes(p_intent text,p_subject uuid)
RETURNS TABLE(kind text,aggregate_id uuid,payload jsonb) LANGUAGE sql STABLE AS $$
 WITH candidates AS (
  SELECT e.id,doc.id AS document_id,jsonb_strip_nulls(jsonb_build_object('entity_type',e.entity_type,
   'parent_type',parent.entity_type,'post_kind',p.content_kind,'document_type',doc.doc_type,'document_role',doc.role)) AS facts
  FROM entity e LEFT JOIN entity parent ON parent.id=e.parent_id LEFT JOIN post p ON p.id=e.id
  LEFT JOIN LATERAL (SELECT d.* FROM document d JOIN entity de ON de.id=d.id
   WHERE de.parent_id=e.id AND d.role='content') doc ON true
  WHERE e.id=p_subject
 ), routes AS (
  SELECT t.namespace||'.'||t.name AS kind,t.options#>'{producer,route}' AS route FROM attribute_type t
  WHERE t.activity_producer_intent=p_intent
 ), matched AS (
  SELECT r.kind,CASE r.route->>'aggregate' WHEN 'self' THEN c.id WHEN 'document' THEN c.document_id END AS id
  FROM candidates c CROSS JOIN routes r WHERE c.facts @> (r.route->'match')
 )
 SELECT kind,id,jsonb_build_object('occurred_at',transaction_timestamp()) FROM matched WHERE id IS NOT NULL
$$;

CREATE FUNCTION activity_selected(p_kind text,p_source jsonb,p_selection jsonb DEFAULT NULL) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT jsonb_typeof(p_source)='object' AND EXISTS(SELECT FROM
  (SELECT COALESCE(p_selection,(SELECT options#>'{activity,selection}' FROM attribute_type WHERE kind='outbox' AND namespace||'.'||name=p_kind)) s) d,
  jsonb_array_elements(CASE WHEN jsonb_typeof(d.s)='array' THEN d.s ELSE jsonb_build_array(d.s) END) match
 WHERE jsonb_typeof(match)='object' AND match<>'{}'::jsonb AND p_source @> match)
$$;

CREATE FUNCTION activity_projection(p_kind text,p_source jsonb,p_outbox_id bigint,p_activity jsonb DEFAULT NULL)
RETURNS TABLE(id uuid,type text,actor_id uuid,initiator_id uuid,subject_id uuid,scope_id uuid,root_id uuid,created_at timestamptz)
LANGUAGE sql STABLE AS $$
 WITH declaration AS MATERIALIZED (
  SELECT COALESCE(p_activity,(SELECT a.options->'activity' FROM attribute_type a
   WHERE a.kind='outbox' AND a.namespace||'.'||a.name=p_kind)) AS a,c.options->'activity_materialization' AS c
  FROM entity_type_config c WHERE c.entity_type='platform' AND p_outbox_id>0
 ), fields AS (
  SELECT d.a->>'legacy_kind' AS type,jsonb_object_agg(f.key,p_source#>ARRAY(SELECT jsonb_array_elements_text(f.value))) AS v,
   digest(uuid_send((d.c->>'identity_namespace')::uuid)||convert_to(p_outbox_id::text,'UTF8'),'sha1') AS h
  FROM declaration d CROSS JOIN LATERAL jsonb_each(d.a->'fields') f
  WHERE d.a ? 'selection' AND activity_selected(p_kind,p_source,d.a->'selection')
  GROUP BY d.a,d.c
 )
 SELECT encode(substring(set_byte(set_byte(h,6,(get_byte(h,6)&15)|80),8,(get_byte(h,8)&63)|128) FROM 1 FOR 16),'hex')::uuid,
  type,(v->>'actor')::uuid,(v->>'initiator')::uuid,(v->>'subject')::uuid,
  (v->>'scope')::uuid,(v->>'root')::uuid,(v->>'occurred_at')::timestamptz FROM fields
$$;


-- One validated declaration serves the score window and ranking exclusions.
CREATE FUNCTION space_activity_policy(p_options jsonb)
RETURNS TABLE("window" interval,excluded text[]) LANGUAGE plpgsql STABLE AS $$
DECLARE policy_ jsonb:=p_options->'space_activity_policy'; seconds_ double precision; window_ interval;
BEGIN
 -- the scope's one legal value (own) is code, not a declared key.
 IF jsonb_typeof(policy_) IS DISTINCT FROM 'object' THEN
  RAISE EXCEPTION 'space activity policy requires an object' USING ERRCODE='AKV04'; END IF;
 IF jsonb_typeof(policy_->'window_seconds') IS DISTINCT FROM 'number' THEN
  RAISE EXCEPTION 'space activity policy requires a positive numeric window' USING ERRCODE='AKV04'; END IF;
 BEGIN
  seconds_:=(policy_->>'window_seconds')::double precision;
  window_:=seconds_*interval '1 second';
  PERFORM now()-window_;
 EXCEPTION WHEN numeric_value_out_of_range OR datetime_field_overflow OR interval_field_overflow THEN
  RAISE EXCEPTION 'space activity policy window is outside the interval range' USING ERRCODE='AKV04';
 END;
 IF seconds_<=0 OR window_<=interval '0 seconds' THEN
  RAISE EXCEPTION 'space activity policy requires a positive window' USING ERRCODE='AKV04'; END IF;
 IF jsonb_typeof(policy_->'excluded_types') IS DISTINCT FROM 'array' THEN
  RAISE EXCEPTION 'space activity policy requires an exclusion array' USING ERRCODE='AKV04'; END IF;
 IF EXISTS(SELECT 1 FROM jsonb_array_elements(policy_->'excluded_types') v WHERE jsonb_typeof(v) IS DISTINCT FROM 'string') THEN
  RAISE EXCEPTION 'space activity policy exclusions must be strings' USING ERRCODE='AKV04'; END IF;
 RETURN QUERY SELECT window_,ARRAY(SELECT jsonb_array_elements_text(policy_->'excluded_types'));
END $$;


-- Structural factory; the intent owns authorization, schema normalization and side effects.
-- The VC's description, its vc_settings values over the
-- creation defaults, the knowledge base's display name and the persona's preallocated id; the initial status is the
-- core.agent_initial_state value of the knowledge kind.
CREATE OR REPLACE FUNCTION create_agent_graph(p_account uuid,p_handle text,p_display_name text,
 p_engine text,p_config jsonb,p_knowledge_source text,p_knowledge_entity_id uuid DEFAULT NULL,
 p_created_by uuid DEFAULT NULL,p_id uuid DEFAULT NULL,p_knowledge_base_id uuid DEFAULT NULL,
 p_description text DEFAULT NULL,p_settings jsonb DEFAULT NULL,p_knowledge_display_name text DEFAULT NULL,
 p_persona_id uuid DEFAULT NULL)
RETURNS jsonb LANGUAGE plpgsql AS $$
DECLARE defaults_ jsonb; agent_ uuid; kb_ uuid; selected_ uuid; kind_ text; agent_kind_ public.authz_agent_kind;
 settings_type_ uuid; platform_settings_type_ uuid; persona_ uuid; status_ text;
BEGIN
 SELECT options->'creation_defaults' INTO STRICT defaults_ FROM entity_type_config WHERE entity_type='virtual_contributor';
 IF NOT EXISTS(SELECT 1 FROM account WHERE id=p_account) THEN
  RAISE EXCEPTION 'agent requires a hosting account' USING ERRCODE='23503'; END IF;
 IF p_engine IS NULL OR jsonb_typeof(p_config) IS DISTINCT FROM 'object' THEN
  RAISE EXCEPTION 'agent requires an engine and normalized object config' USING ERRCODE='22023'; END IF;
 IF p_settings IS NOT NULL AND jsonb_typeof(p_settings)<>'object' THEN
  RAISE EXCEPTION 'agent settings must be an object' USING ERRCODE='22023'; END IF;
 IF p_knowledge_source IS NULL OR p_knowledge_source NOT IN ('owned','space','documents','external','none')
    OR (p_knowledge_source IN ('space','documents')) IS DISTINCT FROM (p_knowledge_entity_id IS NOT NULL) THEN
  RAISE EXCEPTION 'agent knowledge source and selection disagree' USING ERRCODE='22023'; END IF;
 IF p_knowledge_entity_id IS NOT NULL AND NOT EXISTS( -- knowledge_base is an entity type
   SELECT 1 FROM entity WHERE id=p_knowledge_entity_id AND entity_type IN ('space','knowledge_base')) THEN
  RAISE EXCEPTION 'agent selected knowledge must be a space or knowledge base' USING ERRCODE='23503'; END IF;
 SELECT id INTO STRICT settings_type_ FROM attribute_type WHERE namespace='core' AND name='vc_settings';
 SELECT id INTO STRICT platform_settings_type_ FROM attribute_type WHERE namespace='core' AND name='vc_platform_settings';
 persona_:=create_entity_with_profile('ai_persona',
   (SELECT id FROM entity WHERE entity_type='ai_server' AND parent_id=platform_id()),NULL,NULL,
   p_created_by=>p_created_by,p_id=>p_persona_id,p_detail=>jsonb_build_object('engine',p_engine,'config',p_config));
 kb_:=COALESCE(p_knowledge_base_id,uuidv7());
 kind_:=CASE WHEN p_knowledge_source='owned' THEN 'space' ELSE p_knowledge_source END;
 SELECT c.value INTO status_ FROM choice c JOIN choice_set cs ON cs.id=c.choice_set_id
   JOIN attribute_type a ON a.id=cs.attribute_type_id
   WHERE a.namespace='core' AND a.name='agent_initial_state' AND cs.owner_entity_id=platform_id() AND cs.name=kind_;
 IF status_ IS NULL THEN
  RAISE EXCEPTION 'knowledge kind % declares no initial state',kind_ USING ERRCODE='23514'; END IF;
 selected_:=CASE WHEN p_knowledge_source='owned' THEN kb_ ELSE p_knowledge_entity_id END;
 agent_kind_:=(defaults_->>'kind')::public.authz_agent_kind;
 SET CONSTRAINTS agent_knowledge_entity_id_fkey DEFERRED;
 agent_:=create_entity_with_profile('virtual_contributor',p_account,p_handle,p_display_name,
   p_description=>p_description,p_created_by=>p_created_by,p_id=>p_id,
   p_detail=>jsonb_build_object('kind',agent_kind_,'ai_persona_id',persona_,'knowledge_kind',kind_,
     'knowledge_entity_id',selected_,'listed',defaults_->'listed','discovery_scope',defaults_->'discovery_scope',
     'status',status_));
 PERFORM create_entity_with_profile('knowledge_base',agent_,NULL,
   COALESCE(p_knowledge_display_name,defaults_->>'knowledge_display_name'),
   p_created_by=>p_created_by,p_id=>kb_);
 SET CONSTRAINTS agent_knowledge_entity_id_fkey IMMEDIATE;
 INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by) VALUES
   (agent_,settings_type_,defaults_->'settings'||COALESCE(p_settings,'{}'::jsonb),p_created_by),
   (agent_,platform_settings_type_,defaults_->'platform_settings',p_created_by);
 RETURN jsonb_build_object('agent_id',agent_,'knowledge_base_id',kb_);
END $$;


-- authz-v0.1 checked entry and private native E/H ABI.
CREATE FUNCTION public.authz_bound_identity() RETURNS public.authz_binding
LANGUAGE plpgsql STABLE SET search_path = pg_catalog, public AS $$
DECLARE
  requester_ uuid := public.bound_requester();
  effective_ uuid := public.bound_actor();
BEGIN
  IF requester_ IS NULL OR effective_ IS NULL
    OR EXISTS (
      SELECT FROM (VALUES(requester_),(effective_)) AS subject(id)
      WHERE NOT EXISTS (
        SELECT FROM public.entity e JOIN public.entity_type_config c USING(entity_type)
        WHERE e.id=subject.id AND c.is_actor
      )
    ) THEN
    RAISE EXCEPTION 'authorization requires bound declared actors' USING ERRCODE='AKZ01';
  END IF;
  RETURN ROW(requester_,effective_,effective_)::public.authz_binding;
END $$;

-- Live carrier declarations and explicit served-domain metadata. No derived state.
-- (1) the node: every entity with its kind, from the tables that carry a kind (no new column, no writer change)

-- (5) which type/kind has complete rules: NULL = not served, {} = served (kindless or every kind), else the listed kinds

--     served only for these privileges (NULL = every privilege), and only where this condition group holds at the node (NULL = everywhere)

ALTER TABLE public.entity_type_config ADD CONSTRAINT authz_served_condition_fk
  FOREIGN KEY(authz_served_condition) REFERENCES public.condition_group(id);
CREATE TYPE public.authz_subject AS (
  actor uuid,
  live boolean,
  audiences public.authz_audience[],
  mask public.authz_delegation_mask
);

CREATE FUNCTION public.authz_subject_row(p_actor uuid)
RETURNS public.authz_subject LANGUAGE plpgsql STABLE AS $$
BEGIN
  RETURN (
  SELECT ROW(e.id,(carrier.value).live,CASE WHEN (carrier.value).live THEN COALESCE(c.authz_audiences,
    (SELECT a.audiences FROM pg_catalog.unnest(c.authz_kind_audiences) a
      WHERE a.kind=(carrier.value).kind),'{}'::public.authz_audience[]) ELSE '{}'::public.authz_audience[] END,NULL)::public.authz_subject
  FROM public.entity e CROSS JOIN LATERAL (
    SELECT c.authz_audiences,c.authz_kind_audiences FROM public.entity_type_config c
    WHERE c.entity_type=e.entity_type AND c.is_actor OFFSET 0
  ) c CROSS JOIN LATERAL (
    SELECT public.authz_native_carrier(e.id) AS value OFFSET 0
  ) carrier WHERE e.id=p_actor);
END $$;
REVOKE ALL ON FUNCTION public.authz_subject_row(uuid) FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.authz_subject_of(p_requester uuid,p_effective uuid)
RETURNS public.authz_subject LANGUAGE plpgsql STABLE AS $$
DECLARE result_ public.authz_subject; mask_ public.authz_delegation_mask;
BEGIN
  IF p_requester IS NULL OR p_effective IS NULL THEN
    RAISE EXCEPTION 'bound acting identity required' USING ERRCODE='AKZ01';
  END IF;
  result_ := public.authz_subject_row(p_effective);
  IF result_.actor IS NULL THEN
    RAISE EXCEPTION 'authorization requires a declared evaluated actor' USING ERRCODE='AKZ01';
  END IF;
  IF p_requester<>p_effective OR NOT result_.live THEN
    IF NOT EXISTS (
      SELECT FROM public.entity e JOIN public.entity_type_config c USING(entity_type)
      WHERE e.id=p_requester AND c.is_actor
    ) THEN
      RAISE EXCEPTION 'authorization requires a declared requester actor' USING ERRCODE='AKZ01';
    END IF;
    IF NOT public.actor_acts_for(p_requester,p_effective) THEN
      mask_ := public.delegation_grant_for(p_requester,p_effective);
      IF mask_ IS NOT DISTINCT FROM NULL THEN
        RAISE EXCEPTION 'bound acting identity is not admitted'
          USING ERRCODE='42501',DETAIL='authz_acting_admission_denied';
      END IF;
      result_.mask := mask_;
    END IF;
  END IF;
  RETURN result_;
END $$;
REVOKE ALL ON FUNCTION public.authz_subject_of(uuid,uuid) FROM PUBLIC;

CREATE EXTENSION authz_v01_native WITH SCHEMA public;

CREATE OR REPLACE FUNCTION public.authz_evaluate(p_demands public.authz_demand[],
  p_proofs boolean DEFAULT false) RETURNS SETOF public.authz_decision
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog,public AS $$
BEGIN
  IF p_proofs IS NOT FALSE THEN
    RAISE EXCEPTION USING ERRCODE=CASE WHEN p_proofs THEN '0A000' ELSE '22023' END,
      MESSAGE=CASE WHEN p_proofs THEN 'authorization proofs require access inspection'
        ELSE 'authorization evaluation mode is required' END;
  END IF;
  RETURN QUERY SELECT r.* FROM public.authz_native_check(
    public.authz_subject_of(public.bound_requester(),public.bound_actor()),p_demands,false) r;
END $$;

-- Public-read annotation only. It never changes the bound acting identity and
-- cannot request another actor or a write privilege. Callers still gate the face.
CREATE OR REPLACE FUNCTION public.authz_public_read(p_targets uuid[])
RETURNS TABLE(target uuid,allowed boolean)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public AS $$
DECLARE
  binding_ public.authz_binding := ROW(public.bound_requester(),public.bound_actor(),NULL)::public.authz_binding;
  demands_ public.authz_demand[];
  privilege_ public.authz_privilege;
BEGIN
  IF p_targets IS NULL OR (cardinality(p_targets)>0 AND array_ndims(p_targets)<>1) THEN
    RAISE EXCEPTION 'invalid public-read targets' USING ERRCODE='22023';
  END IF;
  SELECT (array_agg(e.id))[1],c.authz_public_annotation INTO binding_.evaluated,privilege_
  FROM public.entity_type_config c
  CROSS JOIN LATERAL (
    SELECT n.id FROM public.entity n WHERE n.entity_type=c.entity_type LIMIT 2
  ) e
  WHERE c.is_actor AND c.authz_public_annotation IS NOT NULL
  GROUP BY c.authz_public_annotation HAVING count(*)=1;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'public authorization annotation is not declared' USING ERRCODE='0A000';
  END IF;
  SELECT COALESCE(array_agg(ROW(t.id,privilege_)::public.authz_demand),
    '{}'::public.authz_demand[]) INTO demands_ FROM unnest(p_targets) t(id);
  PERFORM public.authz_subject_of(binding_.requester,binding_.effective);
  RETURN QUERY SELECT r.target,r.allowed FROM public.authz_native_check(
    public.authz_subject_row(binding_.evaluated),demands_,false) r;
END $$;

-- Runtime receives only the checked entries. Their owner must be a non-runtime
-- installer role; runtime must not own/replace functions or create in public.
-- Installation grants required EXECUTE to the runtime role explicitly.
REVOKE ALL ON FUNCTION public.authz_evaluate(public.authz_demand[],boolean) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.authz_public_read(uuid[]) FROM PUBLIC;


-- The sole structural blueprint expansion. IDs are requested data, never proof.
CREATE FUNCTION public.authz_plan_copy(parent uuid,account uuid,
  p_mode public.authz_copy_mode,p_operation public.authz_privilege,p_operation_resource uuid,
  blueprint jsonb,p_requested public.authz_copy_plan)
RETURNS public.authz_copy_plan LANGUAGE plpgsql VOLATILE
SET search_path=pg_catalog,public,pg_temp AS $plan$
DECLARE
  binding_ public.authz_binding := public.authz_bound_identity();
  actor uuid := binding_.effective;
  mint_ boolean := p_requested IS NOT DISTINCT FROM NULL::public.authz_copy_plan;
  result_ public.authz_copy_plan;
  r record; q record; item jsonb;
  i integer; key_ text; parent_key text; root_key text;
  type_ public.authz_entity_type; kind_ public.authz_entity_kind;
  account_type public.authz_entity_type;
  new_id uuid; target_id uuid; parent_ uuid; bucket_ uuid; set_ uuid; value_ uuid;
  parent_bucket uuid; source_file uuid; file_id_ uuid; digest_ text; ids_ uuid[];
  mode_ public.authz_copy_node_mode;
  adopted uuid[] := '{}';
  node_types jsonb := '{}'; node_positions jsonb; node_ids jsonb; node_buckets jsonb;
  choice_set_keys jsonb := '{}'; value_ids jsonb := '{}';
  asset_sources jsonb := '{}'; used_assets jsonb;
  space_paths jsonb; reference_paths jsonb;
BEGIN
  IF p_operation IS NULL OR p_operation_resource IS NULL
      OR p_operation_resource='00000000-0000-0000-0000-000000000000'::uuid
      OR NOT EXISTS(SELECT FROM public.entity e WHERE e.id=p_operation_resource) THEN
    RAISE EXCEPTION 'copy plan requires the exact operation/resource' USING ERRCODE='AKB01';
  END IF;
  IF NOT mint_ THEN
    IF (p_requested.requester,p_requested.effective) IS DISTINCT FROM
        (binding_.requester,binding_.effective) THEN
      RAISE EXCEPTION 'copy plan identity differs from bound pair' USING ERRCODE='AKZ01';
    END IF;
    IF (p_requested.parent,p_requested.account,p_requested.mode,p_requested.operation,
        p_requested.operation_resource,p_requested.blueprint) IS DISTINCT FROM
        (parent,account,p_mode,p_operation,p_operation_resource,blueprint) THEN
      RAISE EXCEPTION 'malformed requested copy plan' USING ERRCODE='AKB01';
    END IF;
  END IF;
  SELECT options->'reference_paths' INTO space_paths
    FROM public.attribute_type WHERE namespace='core' AND name='space_settings';
  IF p_mode IS NULL OR p_mode NOT IN ('create','copy') THEN
    RAISE EXCEPTION 'invalid factory mode' USING ERRCODE='AKB01';
  END IF;
  IF parent IS NULL OR actor IS NULL OR blueprint IS NULL
     OR jsonb_typeof(blueprint) IS DISTINCT FROM 'object' THEN
    RAISE EXCEPTION 'invalid blueprint destination or envelope' USING ERRCODE='AKB01';
  END IF;
  IF EXISTS (SELECT 1 FROM jsonb_object_keys(blueprint) z(key)
             WHERE z.key <> ALL(ARRAY['v','root','nodes','choiceSets','labels','references',
                                     'links','defaults','files','assets','artifacts','bindings']))
     OR blueprint->'v' IS DISTINCT FROM '1'::jsonb
     OR jsonb_typeof(blueprint->'root') IS DISTINCT FROM 'string'
     OR jsonb_typeof(blueprint->'nodes') IS DISTINCT FROM 'array'
     OR jsonb_typeof(blueprint->'choiceSets') IS DISTINCT FROM 'array'
     OR jsonb_typeof(blueprint->'labels') IS DISTINCT FROM 'array'
     OR jsonb_typeof(blueprint->'references') IS DISTINCT FROM 'array'
     OR jsonb_typeof(blueprint->'links') IS DISTINCT FROM 'array'
     OR jsonb_typeof(blueprint->'defaults') IS DISTINCT FROM 'array'
     OR jsonb_typeof(blueprint->'files') IS DISTINCT FROM 'array'
     OR jsonb_typeof(blueprint->'assets') IS DISTINCT FROM 'object'
     OR jsonb_typeof(blueprint->'artifacts') IS DISTINCT FROM 'object'
     OR jsonb_typeof(blueprint->'bindings') IS DISTINCT FROM 'object'
     OR jsonb_typeof(blueprint#>'{bindings,assets}') IS DISTINCT FROM 'object'
     OR jsonb_typeof(blueprint#>'{bindings,documents}') IS DISTINCT FROM 'object'
     OR EXISTS (SELECT 1 FROM jsonb_object_keys(blueprint->'bindings') z(key)
                WHERE z.key <> ALL(ARRAY['assets','documents']))
     OR jsonb_array_length(blueprint->'nodes')=0 THEN
    RAISE EXCEPTION 'malformed or unsupported blueprint envelope' USING ERRCODE='AKB01';
  END IF;
  root_key:=blueprint->>'root';

  -- SQL owns this structural envelope validation. Engine/payload schemas are app obligations. SQL checks
  -- local graph identity, declarative clone switches and required asset bindings.
  IF EXISTS (SELECT 1 FROM jsonb_array_elements(blueprint->'nodes') n GROUP BY n->>'key' HAVING count(*)>1) THEN
    RAISE EXCEPTION 'duplicate blueprint node key' USING ERRCODE='AKB01';
  END IF;
  SELECT jsonb_object_agg(n.value->>'key',n.value->>'type'),jsonb_object_agg(n.value->>'key',n.ordinality)
    INTO node_types,node_positions FROM jsonb_array_elements(blueprint->'nodes') WITH ORDINALITY n
    WHERE n.value->>'key' IS NOT NULL;
  i:=0;
  FOR r IN SELECT x.value AS item FROM jsonb_array_elements(blueprint->'nodes') x LOOP
    item:=r.item; i:=i+1;
    key_:=item->>'key'; parent_key:=item->>'parent'; type_:=item->>'type';
    IF item ? 'adopt' THEN
      IF p_mode<>'create' OR type_ IS DISTINCT FROM 'document' OR i=1
         OR node_types->>root_key IS DISTINCT FROM 'post' OR parent_key IS DISTINCT FROM root_key
         OR key_ IS NULL OR key_='' OR jsonb_typeof(item->'adopt') IS DISTINCT FROM 'string'
         OR item->>'role' IS NULL OR item->>'role' NOT IN ('CONTENT','RESPONSE_DEFAULT')
         OR EXISTS (SELECT 1 FROM jsonb_object_keys(item) z(key)
           WHERE z.key<>ALL(ARRAY['key','parent','type','adopt','role'])) THEN
        RAISE EXCEPTION 'invalid draft adoption node' USING ERRCODE='AKB02';
      END IF;
      new_id:=(item->>'adopt')::uuid;
      IF new_id=ANY(adopted) THEN RAISE EXCEPTION 'duplicate draft adoption' USING ERRCODE='AKB02'; END IF;
      adopted:=array_append(adopted,new_id);
      CONTINUE;
    END IF;
    IF jsonb_typeof(item)<>'object' OR key_ IS NULL OR key_=''
       OR type_ IS NULL OR type_ NOT IN ('space','post','document')
       OR jsonb_typeof(item->'profile') IS DISTINCT FROM 'object'
       OR jsonb_typeof(item->'data') IS DISTINCT FROM 'object'
       OR jsonb_typeof(item->'attributes') IS DISTINCT FROM 'array'
       OR (i=1 AND (key_<>root_key OR parent_key IS NOT NULL))
       OR (i>1 AND (parent_key IS NULL OR NOT node_types ? parent_key OR (node_positions->>parent_key)::integer>=i))
       OR (i>1 AND type_='post' AND node_types->>parent_key='post')
       OR EXISTS (SELECT 1 FROM jsonb_object_keys(item) z(key)
                  WHERE z.key <> ALL(ARRAY['key','parent','type','profile','data','attributes'])) THEN
      RAISE EXCEPTION 'invalid blueprint node %',i USING ERRCODE='AKB01';
    END IF;
    IF type_='space' THEN -- the switches are template-supplied entity_fact rows
      PERFORM blueprint_portable_value(item#>'{data,settings}',space_paths,true); END IF;
    FOR q IN SELECT x.value AS item FROM jsonb_array_elements(item->'attributes') x LOOP
      IF NOT EXISTS (SELECT 1 FROM attribute_type t
                     WHERE t.namespace||'.'||t.name=q.item->>'type'
                       AND (blueprint_clone(t.options) OR (p_mode='create' AND COALESCE(t.options->>'internal','false')<>'true')) AND NOT t.options ? 'storage'
                       AND t.kind IN ('section','setting') AND attribute_applies(t,type_,(item#>>'{data,content_kind}')::public.authz_entity_kind)) THEN
        RAISE EXCEPTION 'non-clone attribute' USING ERRCODE='AKB01';
      END IF;
      PERFORM blueprint_portable_value(q.item->'value',t.options->'reference_paths',true)
        FROM attribute_type t WHERE t.namespace||'.'||t.name=q.item->>'type';
    END LOOP;
  END LOOP;
  IF EXISTS (SELECT 1 FROM jsonb_array_elements(blueprint->'nodes') n
      WHERE n ? 'adopt' AND EXISTS (SELECT 1 FROM jsonb_array_elements(
        (blueprint->'choiceSets')||(blueprint->'labels')||(blueprint->'references')||
        (blueprint->'links')||(blueprint->'defaults')||(blueprint->'files')) c WHERE c->>'owner'=n->>'key')) THEN
    RAISE EXCEPTION 'adoption cannot overwrite draft metadata' USING ERRCODE='AKB02';
  END IF;
  FOR r IN SELECT x.value AS item FROM jsonb_array_elements(blueprint->'choiceSets') x LOOP
    item:=r.item; key_:=item->>'key';
    IF key_ IS NULL OR key_='' OR choice_set_keys ? key_
       OR NOT node_types ? (item->>'owner')
       OR jsonb_typeof(item->'values')<>'array'
       OR NOT EXISTS (SELECT 1 FROM attribute_type t
         WHERE t.namespace||'.'||t.name=item->>'type'
           AND t.kind='choice_set' AND blueprint_clone(t.options)) THEN
      RAISE EXCEPTION 'invalid local choice_set' USING ERRCODE='AKB01';
    END IF;
    SELECT options->'reference_paths' INTO reference_paths FROM attribute_type WHERE namespace||'.'||name=item->>'type';
    PERFORM blueprint_portable_value(item->'settings',reference_paths,true);
    choice_set_keys:=choice_set_keys||jsonb_build_object(key_,true);
    FOR q IN SELECT x.value AS item FROM jsonb_array_elements(item->'values') x LOOP
      IF q.item->>'key' IS NULL OR value_ids ? (q.item->>'key') THEN
        RAISE EXCEPTION 'duplicate or missing value key' USING ERRCODE='AKB01';
      END IF;
      PERFORM blueprint_portable_value(q.item->'settings',reference_paths,true);
      value_ids:=value_ids||jsonb_build_object(q.item->>'key',true);
    END LOOP;
  END LOOP;
  FOR r IN SELECT x.value AS item FROM jsonb_array_elements(blueprint->'references') x LOOP
    item:=r.item;
    IF item->>'role'='auth_source' OR NOT node_types ? (item->>'owner')
       OR jsonb_typeof(item->'target')<>'object'
       OR (SELECT count(*) FROM jsonb_object_keys(item->'target'))<>1
       OR (item->'target' ? 'local' AND NOT node_types ? (item#>>'{target,local}'))
       OR NOT (item->'target' ? 'local' OR item->'target' ? 'external') THEN
      RAISE EXCEPTION 'invalid local reference' USING ERRCODE='AKB01';
    END IF;
    IF item->'target' ? 'external' THEN PERFORM (item#>>'{target,external}')::uuid; END IF;
  END LOOP;
  FOR r IN SELECT x.value AS item FROM jsonb_array_elements(blueprint->'labels') x LOOP
    IF NOT node_types ? (r.item->>'owner')
       OR (r.item ? 'value' AND NOT value_ids ? (r.item->>'value')) THEN
      RAISE EXCEPTION 'invalid local label' USING ERRCODE='AKB01';
    END IF;
  END LOOP;
  FOR r IN SELECT x.value AS item FROM jsonb_array_elements(blueprint->'defaults') x LOOP
    IF NOT node_types ? (r.item->>'owner')
       OR (r.item->>'stage' IS NOT NULL AND NOT value_ids ? (r.item->>'stage')) THEN
      RAISE EXCEPTION 'invalid local default' USING ERRCODE='AKB01';
    END IF;
    PERFORM (r.item->>'target')::uuid;
  END LOOP;
  FOR r IN SELECT x.value AS item FROM jsonb_array_elements(blueprint->'files') x LOOP
    IF NOT node_types ? (r.item->>'owner')
       OR NOT (r.item->>'role')=ANY(blueprint_roles('files')) THEN
      RAISE EXCEPTION 'invalid explicit file' USING ERRCODE='AKB01';
    END IF;
  END LOOP;
  FOR r IN SELECT x.value AS item FROM jsonb_array_elements(blueprint->'links') x LOOP
    IF NOT node_types ? (r.item->>'owner')
       OR NOT (r.item->>'role')::uuid=ANY(public.blueprint_link_roles()) THEN
      RAISE EXCEPTION 'invalid structural link' USING ERRCODE='AKB01';
    END IF;
  END LOOP;
  FOR r IN SELECT * FROM jsonb_each(blueprint->'artifacts') LOOP
    IF NOT node_types ? r.key OR node_types->>r.key<>'document'
       OR NOT (blueprint->'assets') ? (r.value->>'asset') THEN
      RAISE EXCEPTION 'invalid document artifact' USING ERRCODE='AKB01';
    END IF;
  END LOOP;
  PERFORM blueprint_document_keys(blueprint);
  FOR r IN SELECT * FROM jsonb_each(blueprint->'assets') LOOP
    IF r.key !~ '^[0-9a-f]{64}$' OR r.value->>'digest'<>r.key
       OR (r.value->>'size')::bigint<0
       OR (blueprint#>>ARRAY['bindings','assets',r.key]) !~ '^/api/files/[0-9a-fA-F-]{36}$' THEN
      RAISE EXCEPTION 'invalid asset binding' USING ERRCODE='AKB01';
    END IF;
    asset_sources:=asset_sources||jsonb_build_object(
      r.key,substring(blueprint#>>ARRAY['bindings','assets',r.key] FROM 12));
  END LOOP;
  IF EXISTS (SELECT 1 FROM jsonb_object_keys(blueprint#>'{bindings,assets}') z(key)
             WHERE NOT (blueprint->'assets') ? z.key)
     OR EXISTS (SELECT 1 FROM jsonb_array_elements(blueprint->'files') x
                WHERE NOT asset_sources ? (x->>'asset'))
     OR EXISTS (SELECT 1 FROM jsonb_array_elements(blueprint->'links') x
                WHERE x->>'asset' IS NOT NULL AND NOT asset_sources ? (x->>'asset'))
     OR EXISTS (SELECT 1 FROM jsonb_each(blueprint->'artifacts') x
                WHERE NOT asset_sources ? (x.value->>'asset')
                   OR EXISTS (SELECT 1 FROM jsonb_array_elements_text(x.value->'assets') y(value)
                              WHERE NOT asset_sources ? y.value)) THEN
    RAISE EXCEPTION 'dangling asset key' USING ERRCODE='AKB01';
  END IF;

  SELECT entity_type INTO account_type FROM entity WHERE id=parent;
  IF account_type IS NULL THEN
    RAISE EXCEPTION 'missing destination parent' USING ERRCODE='AKB01';
  END IF;
  IF node_types->>root_key='space' AND account_type='platform' THEN
    IF account IS NULL OR NOT EXISTS (SELECT 1 FROM account host_account WHERE host_account.id=account) THEN
      RAISE EXCEPTION 'L0 space requires a valid account' USING ERRCODE='AKB01';
    END IF;
  ELSIF account IS NOT NULL THEN
    RAISE EXCEPTION 'account applies only to L0 space' USING ERRCODE='AKB01';
  END IF;


  result_:=ROW(parent,account,p_mode,p_operation,p_operation_resource,
    binding_.requester,binding_.effective,blueprint,
    '{}'::public.authz_copy_plan_node[],'{}'::public.authz_copy_plan_choice_set[],
    '{}'::public.authz_copy_plan_choice[],'{}'::public.authz_copy_plan_label[],
    '{}'::public.authz_copy_plan_file[])::public.authz_copy_plan;
  parent_bucket:=public.entity_bucket(parent);
  FOR r IN SELECT value AS item,ordinality AS ord
      FROM jsonb_array_elements(blueprint->'nodes') WITH ORDINALITY LOOP
    item:=r.item; key_:=item->>'key'; parent_key:=item->>'parent';
    type_:=(item->>'type')::public.authz_entity_type;
    mode_:=CASE WHEN item ? 'adopt' THEN 'adopt'::public.authz_copy_node_mode
      ELSE 'new'::public.authz_copy_node_mode END;
    IF mode_='adopt' THEN
      new_id:=(item->>'adopt')::uuid;
      SELECT d.doc_type INTO kind_ FROM public.document d
        JOIN public.entity e ON e.id=d.id AND e.entity_type='document'
        WHERE d.id=new_id;
      IF NOT FOUND THEN RAISE EXCEPTION 'missing adopted document' USING ERRCODE='AKB02'; END IF;
    ELSE
      IF mint_ THEN new_id:=uuidv7();
      ELSE SELECT n.id INTO new_id FROM unnest(p_requested.nodes) n WHERE n.key=key_; END IF;
      kind_:=(CASE type_ WHEN 'space' THEN item#>>'{data,kind}'
        WHEN 'post' THEN item#>>'{data,content_kind}' ELSE item#>>'{data,doc_type}' END)::public.authz_entity_kind;
    END IF;
    IF r.ord=1 THEN parent_:=parent; bucket_:=parent_bucket;
    ELSE SELECT n.id,n.bucket INTO parent_,bucket_ FROM unnest(result_.nodes) n WHERE n.key=parent_key; END IF;
    IF type_='space' THEN bucket_:=new_id; END IF;
    IF new_id IS NULL OR kind_ IS NULL OR parent_ IS NULL OR bucket_ IS NULL THEN
      RAISE EXCEPTION 'incomplete copy node identity/graph' USING ERRCODE='AKB01';
    END IF;
    result_.nodes:=array_append(result_.nodes,ROW(key_,new_id,mode_,type_,kind_,parent_,bucket_)::public.authz_copy_plan_node);
  END LOOP;
  SELECT jsonb_object_agg(n.key,n.id),jsonb_object_agg(n.key,n.bucket)
    INTO node_ids,node_buckets FROM unnest(result_.nodes) n;

  FOR r IN SELECT value AS item FROM jsonb_array_elements(blueprint->'choiceSets') LOOP
    item:=r.item; key_:=item->>'key';
    IF mint_ THEN new_id:=uuidv7();
    ELSE SELECT s.id INTO new_id FROM unnest(p_requested.choice_sets) s WHERE s.key=key_; END IF;
    SELECT n.id INTO parent_ FROM unnest(result_.nodes) n WHERE n.key=item->>'owner';
    SELECT t.id INTO target_id FROM public.attribute_type t
      WHERE t.namespace||'.'||t.name=item->>'type' AND t.kind='choice_set' AND public.blueprint_clone(t.options);
    IF new_id IS NULL OR parent_ IS NULL OR target_id IS NULL THEN
      RAISE EXCEPTION 'incomplete copy choice-set identity' USING ERRCODE='AKB01'; END IF;
    result_.choice_sets:=array_append(result_.choice_sets,
      ROW(key_,new_id,parent_,target_id)::public.authz_copy_plan_choice_set);
    FOR q IN SELECT value AS item FROM jsonb_array_elements(item->'values') LOOP
      IF mint_ THEN value_:=uuidv7();
      ELSE SELECT c.id INTO value_ FROM unnest(p_requested.choices) c WHERE c.key=q.item->>'key'; END IF;
      IF value_ IS NULL THEN RAISE EXCEPTION 'missing requested choice identity' USING ERRCODE='AKB01'; END IF;
      result_.choices:=array_append(result_.choices,
        ROW(q.item->>'key',value_,new_id)::public.authz_copy_plan_choice);
    END LOOP;
  END LOOP;
  FOR r IN SELECT value AS item,ordinality AS ord
      FROM jsonb_array_elements(blueprint->'labels') WITH ORDINALITY LOOP
    item:=r.item;
    SELECT n.id INTO parent_ FROM unnest(result_.nodes) n WHERE n.key=item->>'owner';
    IF item ? 'value' THEN
      SELECT c.id,c.choice_set INTO value_,set_ FROM unnest(result_.choices) c WHERE c.key=item->>'value';
    ELSE
      SELECT c.id,s.id INTO value_,set_ FROM public.choice c
        JOIN public.choice_set s ON s.id=c.choice_set_id
        JOIN public.attribute_type t ON t.id=s.attribute_type_id
        WHERE s.owner_entity_id IS NULL AND t.namespace||'.'||t.name=item->>'type'
          AND public.blueprint_clone(t.options) AND s.name=item->>'name' AND c.value=item->>'value_text';
    END IF;
    IF parent_ IS NULL OR value_ IS NULL OR set_ IS NULL THEN
      RAISE EXCEPTION 'unresolved copy label' USING ERRCODE='AKB01'; END IF;
    result_.labels:=array_append(result_.labels,
      ROW(r.ord::integer,parent_,set_,value_)::public.authz_copy_plan_label);
  END LOOP;
  WITH carriers AS (
    SELECT n->>'key' AS owner,n#>'{profile,description}' AS value FROM jsonb_array_elements(blueprint->'nodes') n
    UNION ALL SELECT n->>'key',n#>'{data,response_defaults}' FROM jsonb_array_elements(blueprint->'nodes') n WHERE n->>'type'='post'
    UNION ALL SELECT n->>'key',a->'value' FROM jsonb_array_elements(blueprint->'nodes') n
      CROSS JOIN LATERAL jsonb_array_elements(n->'attributes') a JOIN attribute_type t ON t.namespace||'.'||t.name=a->>'type' WHERE t.kind='section'
    UNION ALL SELECT v->>'owner',w->'description' FROM jsonb_array_elements(blueprint->'choiceSets') v
      CROSS JOIN LATERAL jsonb_array_elements(v->'values') w
    UNION ALL SELECT n->>'key',u FROM jsonb_array_elements(blueprint->'nodes') n
      CROSS JOIN LATERAL blueprint_uri_values(n#>'{data,settings}',space_paths) u WHERE n->>'type'='space'
    UNION ALL SELECT n->>'key',u FROM jsonb_array_elements(blueprint->'nodes') n
      CROSS JOIN LATERAL jsonb_array_elements(n->'attributes') a
      JOIN attribute_type t ON t.namespace||'.'||t.name=a->>'type'
      CROSS JOIN LATERAL blueprint_uri_values(a->'value',t.options->'reference_paths') u
    UNION ALL SELECT v->>'owner',u FROM jsonb_array_elements(blueprint->'choiceSets') v
      JOIN attribute_type t ON t.namespace||'.'||t.name=v->>'type'
      CROSS JOIN LATERAL blueprint_uri_values(v->'settings',t.options->'reference_paths') u
    UNION ALL SELECT v->>'owner',u FROM jsonb_array_elements(blueprint->'choiceSets') v
      JOIN attribute_type t ON t.namespace||'.'||t.name=v->>'type'
      CROSS JOIN LATERAL jsonb_array_elements(v->'values') w
      CROSS JOIN LATERAL blueprint_uri_values(w->'settings',t.options->'reference_paths') u
  ), uses AS (
    SELECT owner,m[1] AS digest FROM carriers CROSS JOIN LATERAL regexp_matches(value::text,'blueprint-asset://([0-9a-f]{64})','g') m
      WHERE asset_sources ? m[1]
    UNION SELECT f->>'owner',f->>'asset' FROM jsonb_array_elements(blueprint->'files') f
    UNION SELECT l->>'owner',l->>'asset' FROM jsonb_array_elements(blueprint->'links') l WHERE l->>'asset' IS NOT NULL
    UNION SELECT key,value->>'asset' FROM jsonb_each(blueprint->'artifacts')
    UNION SELECT a.key,e.value FROM jsonb_each(blueprint->'artifacts') a CROSS JOIN LATERAL jsonb_array_elements_text(a.value->'assets') e
  )
  SELECT COALESCE(jsonb_object_agg((node_buckets->>owner)||':'||digest,true),'{}') INTO used_assets FROM uses;
  IF EXISTS (SELECT 1 FROM jsonb_object_keys(asset_sources) a(key) WHERE NOT EXISTS (
    SELECT 1 FROM jsonb_object_keys(used_assets) u(key) WHERE right(u.key,65)=':'||a.key)) THEN
    RAISE EXCEPTION 'unused blueprint asset' USING ERRCODE='AKB01';
  END IF;

  FOR r IN SELECT key FROM jsonb_object_keys(used_assets) z(key) ORDER BY key LOOP
    bucket_:=split_part(r.key,':',1)::uuid; digest_:=split_part(r.key,':',2);
    source_file:=(asset_sources->>digest_)::uuid;
    IF NOT EXISTS(SELECT FROM public.file f WHERE f.id=source_file
      AND f.content_hash=decode(digest_,'hex') AND f.size=(blueprint#>>ARRAY['assets',digest_,'size'])::bigint) THEN
      RAISE EXCEPTION 'unavailable exact blueprint asset' USING ERRCODE='AKB01'; END IF;
    IF mint_ THEN file_id_:=uuidv7();
    ELSE SELECT f.file_id INTO file_id_ FROM unnest(p_requested.files) f
      WHERE f.bucket=bucket_ AND f.digest=decode(digest_,'hex'); END IF;
    IF file_id_ IS NULL THEN RAISE EXCEPTION 'missing requested file id' USING ERRCODE='AKB01'; END IF;
    result_.files:=array_append(result_.files,
      ROW(bucket_,decode(digest_,'hex'),source_file,file_id_)::public.authz_copy_plan_file);
  END LOOP;
  SELECT COALESCE(array_agg(id),'{}'::uuid[]) INTO ids_ FROM (
    SELECT n.id FROM unnest(result_.nodes) n
    UNION ALL SELECT s.id FROM unnest(result_.choice_sets) s
    UNION ALL SELECT c.id FROM unnest(result_.choices) c
    UNION ALL SELECT f.file_id FROM unnest(result_.files) f
  ) identities;
  IF array_position(ids_,NULL) IS NOT NULL
    OR '00000000-0000-0000-0000-000000000000'::uuid=ANY(ids_)
    OR cardinality(ids_)<>(SELECT count(DISTINCT id) FROM unnest(ids_) x(id))
    OR EXISTS(SELECT FROM unnest(result_.nodes) n JOIN public.entity e ON e.id=n.id WHERE n.mode='new')
    OR EXISTS(SELECT FROM unnest(result_.choice_sets) s JOIN public.choice_set actual ON actual.id=s.id)
    OR EXISTS(SELECT FROM unnest(result_.choices) c JOIN public.choice actual ON actual.id=c.id) THEN
    RAISE EXCEPTION 'conflicting requested copy identities' USING ERRCODE='AKB01';
  END IF;
  IF NOT mint_ AND result_ IS DISTINCT FROM p_requested THEN
    RAISE EXCEPTION 'requested copy plan differs from fresh expansion' USING ERRCODE='AKB01';
  END IF;
  RETURN result_;
EXCEPTION WHEN invalid_text_representation OR numeric_value_out_of_range
    OR invalid_datetime_format OR datetime_field_overflow THEN
  RAISE EXCEPTION 'malformed copy plan scalar' USING ERRCODE='AKB01';
END $plan$;

REVOKE ALL ON FUNCTION public.authz_plan_copy(uuid,uuid,public.authz_copy_mode,public.authz_privilege,uuid,jsonb,public.authz_copy_plan) FROM PUBLIC;


-- One validator checks referenced credential roles on both sides of declaration writes.
CREATE FUNCTION public.authz_subject_declarations_validate() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog,public AS $$
BEGIN
  IF EXISTS (
    SELECT FROM public.entity_type_config c CROSS JOIN LATERAL unnest(c.authz_principal_roles) p(role)
      WHERE NOT EXISTS(SELECT FROM public.credential_allowed_role r WHERE r.role::public.authz_relation=p.role)
    UNION ALL
    SELECT FROM public.credential_allowed_role c CROSS JOIN LATERAL unnest(c.principal_roles) p(role)
      WHERE NOT EXISTS(SELECT FROM public.credential_allowed_role r WHERE r.role::public.authz_relation=p.role)
    UNION ALL
    SELECT FROM public.entity_type_config c WHERE c.membership_entry_role IS NOT NULL
      AND NOT EXISTS(SELECT FROM public.credential_allowed_role r
        WHERE r.resource_type=c.entity_type AND r.role::public.authz_relation=c.membership_entry_role)
    UNION ALL
    SELECT FROM public.entity_type_config c WHERE c.membership_invitee_role IS NOT NULL
      AND NOT EXISTS(SELECT FROM public.credential_allowed_role r
        WHERE r.resource_type=c.entity_type AND r.role::public.authz_relation=c.membership_invitee_role::public.authz_relation)
    UNION ALL
    SELECT FROM public.entity_type_config c CROSS JOIN LATERAL unnest(c.revoke_dependents_roles) p(role)
      WHERE NOT EXISTS(SELECT FROM public.credential_allowed_role r
        WHERE r.resource_type=c.entity_type AND r.role::public.authz_relation=p.role::public.authz_relation)
    UNION ALL
    SELECT FROM public.credential_allowed_role r JOIN public.entity_type_config c ON c.entity_type=r.resource_type
      WHERE r.requires_entry_role IS NOT NULL AND
        (r.requires_entry_role IS DISTINCT FROM c.membership_entry_role OR r.role::public.authz_relation=r.requires_entry_role)
  ) THEN RAISE EXCEPTION 'subject declaration has an invalid raw role reference' USING ERRCODE='23514'; END IF;
  IF EXISTS (
    SELECT FROM public.entity_type_config c CROSS JOIN LATERAL unnest(c.authz_kind_audiences) a
      WHERE NOT c.is_actor OR a.kind IS NULL OR a.audiences IS NULL
        OR (cardinality(a.audiences)>0 AND array_ndims(a.audiences)<>1)
        OR array_position(a.audiences,NULL) IS NOT NULL
  ) OR EXISTS (
    SELECT FROM public.entity_type_config c CROSS JOIN LATERAL unnest(c.authz_kind_audiences) a
      GROUP BY c.entity_type,a.kind HAVING count(*)>1
  ) THEN RAISE EXCEPTION 'invalid or duplicate kind audience declaration' USING ERRCODE='23514'; END IF;
  RETURN NULL;
END $$;


CREATE TRIGGER authz_subject_cfg_validate AFTER INSERT OR DELETE OR UPDATE OF
  authz_audiences,authz_principal_roles,credential_wildcard,membership_entry_role,membership_invitee_role,revoke_dependents_roles,authz_kind_audiences,entity_type,is_actor
  ON public.entity_type_config FOR EACH STATEMENT EXECUTE FUNCTION public.authz_subject_declarations_validate();


CREATE TRIGGER authz_subject_car_validate AFTER INSERT OR DELETE OR UPDATE OF
  role,resource_type,principal_roles,requires_entry_role
  ON public.credential_allowed_role FOR EACH STATEMENT EXECUTE FUNCTION public.authz_subject_declarations_validate();


REVOKE ALL ON FUNCTION public.authz_file_access(uuid[],boolean,uuid,text) FROM PUBLIC;

REVOKE ALL ON FUNCTION public.file_read_set(uuid,uuid[]) FROM PUBLIC;

REVOKE ALL ON FUNCTION public.file_access_set(uuid,uuid[]) FROM PUBLIC;


CREATE FUNCTION public.authz_file_occurrence(p_file uuid,p_owner uuid,p_slot text)
RETURNS TABLE(readable boolean,owner_readable boolean,matches bigint)
LANGUAGE sql STABLE SECURITY INVOKER SET search_path=pg_catalog,public AS $$
 SELECT COALESCE((SELECT r.can_read FROM unnest(a.accesses) r WHERE r.id=p_file),false),a.owner_readable,a.matches
 FROM public.authz_file_access(ARRAY[p_file],false,p_owner,p_slot) a
$$;

REVOKE ALL ON FUNCTION public.authz_file_occurrence(uuid,uuid,text) FROM PUBLIC;

REVOKE ALL ON FUNCTION public.matrix_media_access(uuid,uuid[]) FROM PUBLIC;



-- A document takes the context row of its role or draft purpose.
CREATE FUNCTION public.document_creation_privilege(p_context public.authz_creation_context)
RETURNS public.authz_privilege LANGUAGE plpgsql STABLE
SET search_path=pg_catalog,public AS $$
DECLARE operation_ public.authz_privilege;
BEGIN
  SELECT r.privilege INTO operation_ FROM public.entity_type_config c
    CROSS JOIN LATERAL unnest(c.creation_rules) r
    WHERE c.entity_type='document' AND r.context=p_context;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'document creation context is undeclared' USING ERRCODE='23514';
  END IF;
  RETURN operation_;
END $$;


REVOKE ALL ON FUNCTION public.document_creation_privilege(public.authz_creation_context) FROM PUBLIC;


CREATE FUNCTION public.authz_lifecycle_binding(
 p_entity_type public.authz_entity_type,p_kind public.authz_entity_kind,p_column text)
RETURNS public.authz_lifecycle_binding LANGUAGE plpgsql STABLE SET search_path=pg_catalog,public AS $$
DECLARE binding_ public.authz_lifecycle_binding; count_ bigint;
BEGIN
 SELECT b.* INTO binding_ FROM public.entity_type_config c CROSS JOIN LATERAL unnest(c.lifecycle_bindings) b
 WHERE c.entity_type=p_entity_type AND b.entity_kind=p_kind AND b.state_column=p_column;
 GET DIAGNOSTICS count_=ROW_COUNT;
 IF count_<>1 THEN RAISE EXCEPTION 'missing lifecycle binding' USING ERRCODE='0A000'; END IF;
 IF binding_.machine_kind IS NOT NULL AND (SELECT count(*) FROM public.lifecycle_state s
   WHERE s.kind=binding_.machine_kind AND s.initial)<>1 THEN
   RAISE EXCEPTION 'machine requires exactly one initial state' USING ERRCODE='0A000';
 END IF;
 RETURN binding_;
END $$;

CREATE FUNCTION public.lifecycle_declaration_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog,public AS $$
BEGIN
 IF EXISTS(SELECT FROM public.entity_type_config c CROSS JOIN LATERAL unnest(c.lifecycle_bindings) b
   WHERE NOT EXISTS(SELECT FROM pg_catalog.pg_attribute a
     JOIN pg_catalog.pg_class t ON t.oid=a.attrelid JOIN pg_catalog.pg_namespace n ON n.oid=t.relnamespace
     WHERE n.nspname='public' AND t.relname=c.specialization_table
       AND a.attname=b.state_column AND a.attnum>0 AND NOT a.attisdropped)
   OR (b.machine_kind IS NOT NULL AND (SELECT count(*) FROM public.lifecycle_state s
      WHERE s.kind=b.machine_kind AND s.initial)<>1)) THEN
   RAISE EXCEPTION 'lifecycle binding has missing physical column or machine initial' USING ERRCODE='23514';
 END IF;
 IF EXISTS(SELECT FROM public.lifecycle_state s
   WHERE s.effect IS DISTINCT FROM NULL::public.authz_lifecycle_effect
   AND NOT EXISTS(SELECT FROM public.lifecycle_transition t
     WHERE t.kind=s.kind AND t.from_state=s.state AND t.event=(s.effect).completion_event)) THEN
   RAISE EXCEPTION 'lifecycle effect completion has no declared edge' USING ERRCODE='23514';
 END IF;
 RETURN NULL;
END $$;

CREATE CONSTRAINT TRIGGER lifecycle_binding_references AFTER INSERT OR UPDATE OR DELETE ON public.entity_type_config
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.lifecycle_declaration_guard();

CREATE CONSTRAINT TRIGGER lifecycle_effect_references AFTER INSERT OR UPDATE OR DELETE ON public.lifecycle_state
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.lifecycle_declaration_guard();

CREATE CONSTRAINT TRIGGER lifecycle_completion_references AFTER INSERT OR UPDATE OR DELETE ON public.lifecycle_transition
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.lifecycle_declaration_guard();

REVOKE ALL ON FUNCTION public.authz_lifecycle_binding(public.authz_entity_type,public.authz_entity_kind,text),
 public.lifecycle_declaration_guard() FROM PUBLIC;


-- The request entity's parent is its resource.
-- Loaded after the common entity/lifecycle guards and the request table.
CREATE FUNCTION public.membership_request_identity_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog,public AS $$
BEGIN
  IF (NEW.kind='membership_application' AND NEW.state IN ('new','approving'))
    OR (NEW.kind='membership_invitation' AND NEW.state IN ('invited','accepting')) THEN
    IF EXISTS(SELECT FROM public.membership_request r JOIN public.entity re ON re.id=r.id
      WHERE re.parent_id=(SELECT parent_id FROM public.entity WHERE id=NEW.id) AND r.id<>NEW.id AND r.kind=NEW.kind
        AND r.actor_id IS NOT DISTINCT FROM NEW.actor_id AND r.email IS NOT DISTINCT FROM NEW.email
        AND ((r.kind='membership_application' AND r.state IN ('new','approving'))
          OR (r.kind='membership_invitation' AND r.state IN ('invited','accepting')))) THEN
      RAISE EXCEPTION 'an open request for this resource and addressee exists' USING ERRCODE='23505';
    END IF;
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER membership_request_00_identity BEFORE INSERT OR UPDATE
  ON public.membership_request FOR EACH ROW EXECUTE FUNCTION public.membership_request_identity_guard();


REVOKE ALL ON FUNCTION public.membership_request_identity_guard() FROM PUBLIC;

-- Product creation selects the declared initial for explicit kind, never historical replay.
CREATE FUNCTION public.create_membership_request(
  p_id uuid,p_resource uuid,p_kind public.authz_entity_kind,
  p_target uuid,p_email text,p_roles public.authz_credential_role[],
  p_message text,p_answers jsonb,p_language text,p_created_by uuid,
  p_created_at timestamptz,p_parent_request uuid,p_invited_to_parent boolean)
RETURNS uuid LANGUAGE plpgsql SET search_path=pg_catalog,public AS $$
DECLARE initial_ text; binding_ public.authz_lifecycle_binding; progress_ boolean;
BEGIN
  IF p_id IS NULL OR p_resource IS NULL OR p_kind IS NULL OR p_created_at IS NULL
    OR p_roles IS NULL OR (cardinality(p_roles)>0 AND array_ndims(p_roles)<>1)
    OR EXISTS (SELECT FROM unnest(p_roles) role_ WHERE role_ IS NULL) THEN
    RAISE EXCEPTION 'invalid membership request creation input' USING ERRCODE='22023';
  END IF;
  binding_ := public.authz_lifecycle_binding('membership_request',p_kind,'state');
  IF binding_.machine_kind IS NOT NULL THEN
    SELECT s.state INTO initial_ FROM public.lifecycle_state s
      WHERE s.kind=binding_.machine_kind AND s.initial;
  END IF;
  IF p_kind='platform_invitation' THEN progress_ := false; END IF;
  PERFORM id FROM public.entity WHERE id=p_resource;
  IF NOT FOUND THEN RAISE EXCEPTION 'request resource does not exist' USING ERRCODE='23503'; END IF;
  -- the request entity is parented on its resource; no invitee names.
  PERFORM public.create_entity_with_profile('membership_request',p_resource,NULL,NULL,p_created_by=>p_created_by,
    p_id=>p_id,p_created_at=>p_created_at,p_detail=>jsonb_build_object('kind',p_kind,'actor_id',p_target,
      'email',p_email,'state',initial_,'machine',binding_.machine_kind,'profile_created',progress_,
      'roles',p_roles,'message',p_message,'answers',p_answers,'language',p_language,
      'parent_request_id',p_parent_request,'invited_to_parent',p_invited_to_parent));
  -- the synced copies, written as the importer writes
  -- them (cmd/importer/membership/requests_write.sql): the addressee row beside actor_id, the lifecycle_state fact
  -- beside state.
  IF p_target IS NOT NULL THEN
    INSERT INTO public.entity_reference(owner_entity_id,target_entity_id,role) VALUES(p_id,p_target,'addressee');
  END IF;
  IF initial_ IS NOT NULL THEN
    INSERT INTO public.entity_fact(entity_id,entity_type,fact_id,machine,value)
      VALUES(p_id,'membership_request','lifecycle_state',binding_.machine_kind,ROW('string',NULL,NULL,initial_)::public.authz_scalar);
  END IF;
  RETURN p_id;
END $$;
REVOKE ALL ON FUNCTION public.create_membership_request(uuid,uuid,public.authz_entity_kind,
  uuid,text,public.authz_credential_role[],text,jsonb,text,uuid,timestamptz,uuid,boolean) FROM PUBLIC;


REVOKE ALL ON FUNCTION public.membership_request_progress_valid(public.authz_entity_kind,text,boolean),
 public.authz_lifecycle_bindings_valid(public.authz_lifecycle_binding[]) FROM PUBLIC;

-- First served domain: ordinary live ACTIVE L0 READ/READ_META.
-- Compose after actual kind/subject/fact sources and the typed request table.


-- The agency producer is a
-- required operational-input dependency; it must not call the retired evaluator.

CREATE FUNCTION public.authz_identity_rows(p_external uuid)
RETURNS TABLE(actor_id uuid,external_id uuid,binding_state text,entity_type public.authz_entity_type,
 parked_mode text,email text,email_verified boolean,terms boolean,password_cursor timestamp,sessions_not_before timestamptz,platform_sessions_not_before timestamptz)
LANGUAGE sql STABLE SET search_path=pg_catalog,public AS $$
 SELECT b.actor_id,b.external_id::uuid,b.state,e.entity_type,p.mode,u.email,u.email_verified,u.terms,u.password_credential_updated_at,b.sessions_not_before,b.platform_sessions_not_before
 FROM public.identity_binding b JOIN public.entity e ON e.id=b.actor_id
 LEFT JOIN public."user" u ON u.id=b.actor_id LEFT JOIN public.parked_actor p ON p.id=b.actor_id
 WHERE b.provider='kratos' AND (p_external IS NULL OR b.external_id=p_external::text)
 ORDER BY b.actor_id,b.external_id
$$;
CREATE FUNCTION public.authz_identity_find(p_external uuid)
RETURNS TABLE(actor_id uuid,external_id uuid,binding_state text,entity_type public.authz_entity_type,
 parked_mode text,email text,email_verified boolean,terms boolean,password_cursor timestamp,sessions_not_before timestamptz,platform_sessions_not_before timestamptz)
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog,public AS $$
BEGIN
 IF p_external IS NULL THEN RAISE EXCEPTION 'identity key is required' USING ERRCODE='22023'; END IF;
 RETURN QUERY SELECT r.* FROM public.authz_identity_rows(p_external) r;
END $$;
CREATE FUNCTION public.authz_identity_bindings()
RETURNS TABLE(actor_id uuid,external_id uuid,binding_state text,entity_type public.authz_entity_type,
 parked_mode text,email text,email_verified boolean,terms boolean,password_cursor timestamp,sessions_not_before timestamptz,platform_sessions_not_before timestamptz)
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog,public AS $$
BEGIN
 RETURN QUERY SELECT r.* FROM public.authz_identity_rows(NULL) r;
END $$;


CREATE FUNCTION public.authz_identity_audit_policy() RETURNS jsonb
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog,public AS $$
DECLARE policy_ jsonb;
BEGIN
 SELECT options->'audit_categories'->'identity_reconcile' INTO STRICT policy_
 FROM public.entity_type_config WHERE entity_type='platform';
 IF policy_ IS NULL THEN RAISE EXCEPTION 'identity audit declaration is missing' USING ERRCODE='0A000'; END IF;
 RETURN policy_;
END $$;
CREATE FUNCTION public.authz_identity_bootstrap_read() RETURNS jsonb
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog,public AS $$
DECLARE value_ jsonb;
BEGIN
 SELECT m.value INTO STRICT value_ FROM public.attribute_type d
 LEFT JOIN public.entity_attribute m ON m.entity_id=public.platform_id() AND m.attribute_type_id=d.id
 WHERE d.namespace='identity.capture' AND d.name='bootstrapped_at' AND d.kind='setting' AND d.governs='value'
  AND d.allowed_entity_types=ARRAY['platform'::public.authz_entity_type];
 RETURN value_;
END $$;
REVOKE ALL ON FUNCTION public.authz_identity_rows(uuid),public.authz_identity_find(uuid),
 public.authz_identity_bindings(),public.authz_identity_audit_policy(),public.authz_identity_bootstrap_read() FROM PUBLIC;


-- Scope-only handle lookups do not bind the entity type.
CREATE INDEX idx_entity_parent_handle ON entity(parent_id,handle) WHERE handle IS NOT NULL;
-- The calendar joins event posts by ID. The invitation read starts at the holder's accounts.
CREATE INDEX idx_post_event_id ON post(id) INCLUDE (starts_at,starts_on,roll_up) WHERE content_kind='event';
CREATE INDEX idx_credential_account_holder ON credential(actor_id,resource_id) WHERE resource_type='account';
-- Reverse lookups for foreign keys with selective references on the imported copies.
CREATE INDEX idx_entity_creator ON entity(created_by);
CREATE INDEX idx_choice_creator ON choice(created_by);
CREATE INDEX idx_post_publisher ON post(published_by) WHERE published_by IS NOT NULL;
CREATE INDEX idx_file_creator ON file(created_by);
CREATE INDEX idx_label_actor ON label(actor_id) WHERE actor_id IS NOT NULL;
CREATE INDEX idx_entity_attribute_type ON entity_attribute(attribute_type_id,entity_id);
CREATE INDEX idx_entity_attribute_updater ON entity_attribute(updated_by) WHERE updated_by IS NOT NULL;
CREATE INDEX idx_link_creator ON link(created_by);
CREATE INDEX idx_plan_assignment_plan_target ON plan_assignment(plan_id,target_entity_id);
CREATE INDEX idx_space_current_stage ON space(current_stage_id) WHERE current_stage_id IS NOT NULL;
CREATE INDEX idx_gallery_item_creator ON gallery_item(created_by);
CREATE INDEX idx_membership_request_all_actor ON membership_request(actor_id) WHERE actor_id IS NOT NULL;
CREATE INDEX idx_audit_entry_correlation ON audit_entry(correlation_id) WHERE correlation_id IS NOT NULL;
CREATE INDEX idx_audit_entry_effective_actor ON audit_entry(effective_actor_id) WHERE effective_actor_id IS NOT NULL;
CREATE INDEX idx_audit_entry_initiator ON audit_entry(initiator_id) WHERE initiator_id IS NOT NULL;

-- Constraints are INITIAL TABLE declarations, before canonical seed DML.
-- Do not append ALTER TABLE after deferred trigger events.

-- There is no new state enum and no grant-bearing subset of an unsupported rule.
-- Existing DENY/never/internal non-privilege tokens leave read_privilege=NULL;
-- a selected attribute then raises incomplete, preserving the current unsupported boundary.
-- A legitimate explicit empty rule remains PRESENT, e.g. this test value:
-- ROW(NULL,'update',ARRAY[]::public.authz_privilege[],NULL)::public.authz_read_can_rule
-- It yields valid false. A missing row, both arrays NULL, invalid operands or an
-- ambiguous effective (kind,name) MUST NOT yield false: the reader raises incomplete.


-- SpaceCan.update/delete read the space's own UPDATE/DELETE
-- verdicts (platform overrides are grants inside the one evaluator); Can.privileges is the self verdict set the read
-- layer reads, not a rule; createEvent reads the space's CREATE and manageStages its
-- UPDATE_INNOVATION_FLOW; saveAsTemplate (Space and Post) is the one capture rule, source UPDATE and destination
-- CREATE, the entitlement applied beside it by the reader; PostCan.comment is CREATE_MESSAGE on
-- the post's comments room, false without one. PostCan.readAllResponses asks READ_RESPONSES even on an empty form;
-- PostCan.moderateResponses asks CREATE on the nearest containing space. A selected missing action is UNAVAILABLE.
-- Explicit valid empty rule is still representable with any_of ARRAY[] (not NULL).


-- Require the existing Space declaration row; NULL must not be COALESCEd into
-- a new permissive list. Explicit read_field_privileges overrides still win.
-- Keep CHILDREN actual minimum guards: custom id/sortOrder; pinned alpha
-- id/pinned/sortOrder; unpinned alpha id/pinned/displayName. Do not demand the
-- entire order whitelist, default absent source values, or expose hidden nodes.
-- Native data/denied/cursor qualification and protected-head review remain owed.


-- READ_USER_PII is deliberately outside this read domain.


-- BEGIN GENERATED SEED (cmd/tools/gen-migration from db/seed) --
-- Rendered from db/seed by cmd/tools/gen-migration; edit the row files, then `make gen-migration`.

-- attribute_type: attributes/attribute_type.tsv (256 rows)
INSERT INTO public.attribute_type (namespace,name,kind,link_role_key,link_behavior,description,allowed_entity_types,value_schema,governs,read_privilege,options,authz_fact_name,authz_fact_domain,actor_only,authz_masks_acting,allowed_post_kinds) VALUES
 ('about','location.changed.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["refs","authoring"],"properties":{"refs":{"type":"object","required":["subjects"],"properties":{"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"minItems":1,"maxItems":1}},"additionalProperties":false},"authoring":{"type":"boolean"}},"additionalProperties":false}','payload',DEFAULT,'{"owner":"core","destination":"profile.location","producer":{},"bindings":{"geocoding":{"owner":"core","handler":"geocoding","template_scope":"product","class":"reconcile","replay":false,"retention":"7d"}},"replay":{"enabled":false},"retention":{"published_max_age_seconds":604800}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('activity','calendar.event.created.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","allOf":[{"if":{"required":["authoring"],"properties":{"authoring":{"const":false}}},"else":{"not":{"anyOf":[{"required":["parent_set_kind"]},{"required":["parent_visibility"]}]}},"then":{"required":["parent_set_kind","parent_visibility"]}},{"if":{"required":["parent_set_kind"],"properties":{"parent_set_kind":{"const":"space"}}},"then":{"required":["scope_id","root_space_id"]},"else":{"not":{"anyOf":[{"required":["scope_id"]},{"required":["root_space_id"]}]}}}],"required":["attribution","authoring","occurred_at","refs","subject_id"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"scope_id":{"type":"string","format":"uuid"},"authoring":{"type":"boolean"},"subject_id":{"type":"string","format":"uuid"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"},"root_space_id":{"type":"string","format":"uuid"},"parent_set_kind":{"type":"string","minLength":1},"parent_visibility":{"type":"string","minLength":1},"reporting":{"type":"object","required":["chain"],"properties":{"chain":{"type":["array","null"],"items":{"type":"object","required":["id","entity_type"],"properties":{"id":{"type":"string","format":"uuid"},"entity_type":{"type":"string"},"handle":{"type":"string"},"name":{"type":"string"},"post_kind":{"type":"string"},"state":{"type":"string"},"document_type":{"type":"string"},"room_kind":{"type":"string"},"poll_question":{"type":"string"},"form_title":{"type":"string"}},"additionalProperties":false}},"documents":{"type":"array","items":{"type":"object","required":["id","document_type"],"properties":{"id":{"type":"string","format":"uuid"},"document_type":{"type":"string"},"handle":{"type":"string"}},"additionalProperties":false}},"links":{"type":"array","items":{"type":"object","required":["id"],"properties":{"id":{"type":"string","format":"uuid"},"title":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["actor_type"],"properties":{"actor_type":{"type":"string"},"display_name":{"type":"string"},"alkemio":{"type":"boolean"}},"additionalProperties":false}}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"slice05a.activity_intent","activity":{"fields":{"root":["root_space_id"],"actor":["attribution","effective"],"scope":["scope_id"],"subject":["subject_id"],"initiator":["attribution","initiator"],"occurred_at":["occurred_at"]},"subject":{"source":"created event-kind post","entity_types":["post"]},"contract":"event_time_v1","selection":{"authoring":false,"parent_set_kind":"space","parent_visibility":"published"},"binding_ref":"platform.activity_materialization","legacy_kind":"calendar-event-created","legacy_emitter":"server@166037e4:domain/timeline/calendar/calendar.resolver.mutations.ts:63; calendar.service.ts:258-268","emitting_intent":"createPost; committed calendar event-kind post creation in the app transaction","legacy_resource":{"kind":"calendar_event","evidence":"server@166037e4:services/adapters/activity-adapter/activity.adapter.ts:212","crosswalk":"post"}},"bindings":{"activity":{"owner":"core","handler":"activity.materialize","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":"all-retained","expired_outcome":"activation_age_exceeded"}}},"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"}}},"reporting":{"owner":"core","handler":"reporting","class":"fact","template_scope":"product","replay":false,"deliver_new":true}},"producer":{"route":{"match":{"post_kind":"event","entity_type":"post","parent_type":"space"},"intent":"createPost","aggregate":"self"},"fact_fields":{"refs":{"source":"refs"},"scope_id":{"when":{"authoring":false,"parent_set_kind":"space"},"source":"scope_id"},"authoring":{"source":"authoring"},"subject_id":{"source":"subject_id"},"attribution":{"source":"attribution"},"root_space_id":{"when":{"authoring":false,"parent_set_kind":"space"},"source":"root_space_id"},"parent_visibility":{"when":{"authoring":false},"source":"post_status"},"parent_set_kind":{"when":{"authoring":false},"source":"parent_set_kind"}}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"activity","pending_capabilities":[]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('activity','callout.link.added.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","allOf":[{"if":{"required":["authoring"],"properties":{"authoring":{"const":false}}},"else":{"not":{"anyOf":[{"required":["parent_set_kind"]},{"required":["parent_visibility"]}]}},"then":{"required":["parent_set_kind","parent_visibility"]}},{"if":{"required":["parent_set_kind"],"properties":{"parent_set_kind":{"const":"space"}}},"then":{"required":["scope_id","root_space_id"]},"else":{"not":{"anyOf":[{"required":["scope_id"]},{"required":["root_space_id"]}]}}}],"required":["attribution","authoring","occurred_at","refs","subject_id"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"scope_id":{"type":"string","format":"uuid"},"authoring":{"type":"boolean"},"subject_id":{"type":"string","format":"uuid"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"},"root_space_id":{"type":"string","format":"uuid"},"parent_set_kind":{"type":"string","minLength":1},"parent_visibility":{"type":"string","minLength":1}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"slice05a.activity_intent","activity":{"fields":{"root":["root_space_id"],"actor":["attribution","effective"],"scope":["scope_id"],"subject":["subject_id"],"initiator":["attribution","initiator"],"occurred_at":["occurred_at"]},"subject":{"source":"created link response post","entity_types":["post"]},"contract":"event_time_v1","selection":{"authoring":false,"parent_set_kind":"space","parent_visibility":"published"},"binding_ref":"platform.activity_materialization","legacy_kind":"callout-link-added","legacy_emitter":"server@166037e4:domain/collaboration/callout/callout.resolver.mutations.ts:692-748,930-947","emitting_intent":"createPost; committed link contribution creation in the post-intent transaction","legacy_resource":{"kind":"link","evidence":"server@166037e4:services/adapters/activity-adapter/activity.adapter.ts:183","crosswalk":"post"}},"bindings":{"activity":{"owner":"core","handler":"activity.materialize","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":"all-retained","expired_outcome":"activation_age_exceeded"}}}},"producer":{"route":{"match":{"post_kind":"link","entity_type":"post","parent_type":"post"},"intent":"createPost","aggregate":"self"},"fact_fields":{"refs":{"source":"refs"},"scope_id":{"when":{"authoring":false,"parent_set_kind":"space"},"source":"scope_id"},"authoring":{"source":"authoring"},"subject_id":{"source":"subject_id"},"attribution":{"source":"attribution"},"root_space_id":{"when":{"authoring":false,"parent_set_kind":"space"},"source":"root_space_id"},"parent_visibility":{"when":{"authoring":false},"source":"parent_visibility"},"parent_set_kind":{"when":{"authoring":false},"source":"parent_set_kind"}}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"activity","pending_capabilities":[]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('activity','discussion.comment.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","allOf":[{"if":{"required":["authoring"],"properties":{"authoring":{"const":false}}},"else":{"not":{"anyOf":[{"required":["scope_id"]},{"required":["root_space_id"]}]}},"then":{"required":["scope_id","root_space_id"]}}],"required":["attribution","authoring","message_id","occurred_at","refs","subject_id"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"scope_id":{"type":"string","format":"uuid"},"authoring":{"type":"boolean"},"subject_id":{"type":"string","format":"uuid"},"message_id":{"type":"string","format":"uuid"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"},"root_space_id":{"type":"string","format":"uuid"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"slice08.activity_intent","activity":{"subject":{"source":"commented callout post, not a forum discussion or message UUID","entity_types":["post"]},"selection":{"authoring":false},"legacy_kind":"discussion-comment","emitting_intent":"NativeMessageService.Send; new accepted comment on the callout comments room; new callout comment; distinguish response comments through the declared owner relation; only for rooms inside a space tree (no activity for knowledge-base or template content, as legacy)","legacy_resource":{"kind":"callout","evidence":"server@166037e4:services/adapters/activity-adapter/activity.adapter.ts:348","crosswalk":"post"},"fields":{"root":["root_space_id"],"actor":["attribution","effective"],"scope":["scope_id"],"subject":["subject_id"],"initiator":["attribution","initiator"],"occurred_at":["occurred_at"]},"contract":"event_time_v1","binding_ref":"platform.activity_materialization"},"bindings":{"activity":{"owner":"core","handler":"activity.materialize","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":"all-retained","expired_outcome":"activation_age_exceeded"}}}},"producer":{"room_send":{"room_kind":"comments","owner_type":"post","parent_type":"space","post_state":"published","exclude_post_kind":"event"}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"activity","pending_capabilities":[]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('activity','memo.created.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{document}','{"type":"object","allOf":[{"if":{"required":["authoring"],"properties":{"authoring":{"const":false}}},"else":{"not":{"anyOf":[{"required":["parent_set_kind"]},{"required":["parent_visibility"]}]}},"then":{"required":["parent_set_kind","parent_visibility"]}},{"if":{"required":["parent_set_kind"],"properties":{"parent_set_kind":{"const":"space"}}},"then":{"required":["scope_id","root_space_id"]},"else":{"not":{"anyOf":[{"required":["scope_id"]},{"required":["root_space_id"]}]}}}],"required":["attribution","authoring","occurred_at","refs","subject_id"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"scope_id":{"type":"string","format":"uuid"},"authoring":{"type":"boolean"},"subject_id":{"type":"string","format":"uuid"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"},"root_space_id":{"type":"string","format":"uuid"},"parent_set_kind":{"type":"string","minLength":1},"parent_visibility":{"type":"string","minLength":1}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"slice05a.activity_intent","activity":{"fields":{"root":["root_space_id"],"actor":["attribution","effective"],"scope":["scope_id"],"subject":["subject_id"],"initiator":["attribution","initiator"],"occurred_at":["occurred_at"]},"subject":{"source":"created memo document","entity_types":["document"]},"contract":"event_time_v1","selection":{"authoring":false,"parent_set_kind":"space","parent_visibility":"published"},"binding_ref":"platform.activity_materialization","legacy_kind":"memo-created","legacy_emitter":"server@166037e4:domain/collaboration/callout/callout.resolver.mutations.ts:692-748,1016-1030","emitting_intent":"createPost; successful memo contribution creation/adoption in the post-intent transaction","legacy_resource":{"kind":"memo","evidence":"server@166037e4:services/adapters/activity-adapter/activity.adapter.ts:290","crosswalk":"document"}},"bindings":{"activity":{"owner":"core","handler":"activity.materialize","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":"all-retained","expired_outcome":"activation_age_exceeded"}}}},"producer":{"route":{"match":{"post_kind":"document","entity_type":"post","parent_type":"post","document_role":"content","document_type":"richtext"},"intent":"createPost","aggregate":"document"},"fact_fields":{"refs":{"source":"refs"},"scope_id":{"when":{"authoring":false,"parent_set_kind":"space"},"source":"scope_id"},"authoring":{"source":"authoring"},"subject_id":{"source":"subject_id"},"attribution":{"source":"attribution"},"root_space_id":{"when":{"authoring":false,"parent_set_kind":"space"},"source":"root_space_id"},"parent_visibility":{"when":{"authoring":false},"source":"parent_visibility"},"parent_set_kind":{"when":{"authoring":false},"source":"parent_set_kind"}}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"activity","pending_capabilities":[]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('activity','post.comment.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","allOf":[{"if":{"required":["authoring"],"properties":{"authoring":{"const":false}}},"else":{"not":{"anyOf":[{"required":["scope_id"]},{"required":["root_space_id"]}]}},"then":{"required":["scope_id","root_space_id"]}}],"required":["attribution","authoring","message_id","occurred_at","refs","subject_id"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"scope_id":{"type":"string","format":"uuid"},"authoring":{"type":"boolean"},"subject_id":{"type":"string","format":"uuid"},"message_id":{"type":"string","format":"uuid"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"},"root_space_id":{"type":"string","format":"uuid"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"slice08.activity_intent","activity":{"subject":{"source":"commented response post, never message UUID","entity_types":["post"]},"selection":{"authoring":false},"legacy_kind":"post-comment","emitting_intent":"NativeMessageService.Send; new accepted comment on a response post, same message/outbox transaction; new comment only; edits/reactions/redactions/retries do not create another comment activity; only for rooms inside a space tree (no activity for knowledge-base or template content, as legacy)","legacy_resource":{"kind":"post","evidence":"server@166037e4:services/adapters/activity-adapter/activity.adapter.ts:236","crosswalk":"post"},"fields":{"root":["root_space_id"],"actor":["attribution","effective"],"scope":["scope_id"],"subject":["subject_id"],"initiator":["attribution","initiator"],"occurred_at":["occurred_at"]},"contract":"event_time_v1","binding_ref":"platform.activity_materialization"},"bindings":{"activity":{"owner":"core","handler":"activity.materialize","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":"all-retained","expired_outcome":"activation_age_exceeded"}}}},"producer":{"room_send":{"room_kind":"comments","owner_type":"post","parent_type":"post","exclude_post_kind":"event"}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"activity","pending_capabilities":[]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('activity','subspace.created.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{space}','{"type":"object","allOf":[{"if":{"required":["authoring"],"properties":{"authoring":{"const":false}}},"else":{"not":{"anyOf":[{"required":["scope_id"]},{"required":["root_space_id"]},{"required":["parent_type"]}]}},"then":{"required":["scope_id","root_space_id","parent_type"]}}],"required":["attribution","authoring","occurred_at","refs","subject_id"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"scope_id":{"type":"string","format":"uuid"},"authoring":{"type":"boolean"},"subject_id":{"type":"string","format":"uuid"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"},"parent_type":{"type":"string","minLength":1},"root_space_id":{"type":"string","format":"uuid"},"reporting":{"type":"object","required":["chain"],"properties":{"chain":{"type":["array","null"],"items":{"type":"object","required":["id","entity_type"],"properties":{"id":{"type":"string","format":"uuid"},"entity_type":{"type":"string"},"handle":{"type":"string"},"name":{"type":"string"},"post_kind":{"type":"string"},"state":{"type":"string"},"document_type":{"type":"string"},"room_kind":{"type":"string"},"poll_question":{"type":"string"},"form_title":{"type":"string"}},"additionalProperties":false}},"documents":{"type":"array","items":{"type":"object","required":["id","document_type"],"properties":{"id":{"type":"string","format":"uuid"},"document_type":{"type":"string"},"handle":{"type":"string"}},"additionalProperties":false}},"links":{"type":"array","items":{"type":"object","required":["id"],"properties":{"id":{"type":"string","format":"uuid"},"title":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["actor_type"],"properties":{"actor_type":{"type":"string"},"display_name":{"type":"string"},"alkemio":{"type":"boolean"}},"additionalProperties":false}}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"slice05a.activity_intent","activity":{"fields":{"root":["root_space_id"],"actor":["attribution","effective"],"scope":["scope_id"],"subject":["subject_id"],"initiator":["attribution","initiator"],"occurred_at":["occurred_at"]},"subject":{"source":"created child space, not its parent","entity_types":["space"]},"contract":"event_time_v1","selection":{"authoring":false,"parent_type":"space"},"binding_ref":"platform.activity_materialization","legacy_kind":"subspace-created","legacy_emitter":"server@166037e4:domain/space/space/space.resolver.mutations.ts:274; services/adapters/activity-adapter/activity.adapter.ts:53-96","emitting_intent":"createSpace; committed child-space creation in the app transaction","legacy_resource":{"kind":"space","evidence":"server@166037e4:services/adapters/activity-adapter/activity.adapter.ts:90","crosswalk":"space"}},"bindings":{"activity":{"owner":"core","handler":"activity.materialize","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":"all-retained","expired_outcome":"activation_age_exceeded"}}},"reporting":{"owner":"core","handler":"reporting","class":"fact","template_scope":"product","replay":false,"deliver_new":true},"search":{"owner":"core","handler":"search","class":"reconcile","template_scope":"product","replay":false,"deliver_new":true}},"producer":{"route":{"match":{"entity_type":"space","parent_type":"space"},"intent":"createSpace","aggregate":"self"},"fact_fields":{"refs":{"source":"refs"},"scope_id":{"when":{"authoring":false},"source":"parent_scope_id"},"authoring":{"source":"authoring"},"subject_id":{"source":"subject_id"},"attribution":{"source":"attribution"},"parent_type":{"when":{"authoring":false},"source":"parent_type"},"root_space_id":{"when":{"authoring":false},"source":"parent_root_space_id"}}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"activity","pending_capabilities":[]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('activity','update.sent.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","allOf":[{"if":{"required":["authoring"],"properties":{"authoring":{"const":false}}},"else":{"not":{"anyOf":[{"required":["scope_id"]},{"required":["root_space_id"]}]}},"then":{"required":["scope_id","root_space_id"]}}],"required":["attribution","authoring","message_id","occurred_at","refs","subject_id"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"scope_id":{"type":"string","format":"uuid"},"authoring":{"type":"boolean"},"subject_id":{"type":"string","format":"uuid"},"message_id":{"type":"string","format":"uuid"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"},"root_space_id":{"type":"string","format":"uuid"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"slice08.activity_intent","activity":{"subject":{"source":"space updates room; message UUID is a separate reference","entity_types":["room"]},"selection":{"authoring":false},"legacy_kind":"update-sent","emitting_intent":"NativeMessageService.Send; new accepted space-update message, same message/outbox transaction; updates room only; no DM/group/general comment activity or GraphQL message-text fallback; only for rooms inside a space tree (no activity for knowledge-base or template content, as legacy)","legacy_resource":{"kind":"updates","evidence":"server@166037e4:services/adapters/activity-adapter/activity.adapter.ts:440","crosswalk":"room"},"fields":{"root":["root_space_id"],"actor":["attribution","effective"],"scope":["scope_id"],"subject":["subject_id"],"initiator":["attribution","initiator"],"occurred_at":["occurred_at"]},"contract":"event_time_v1","binding_ref":"platform.activity_materialization"},"bindings":{"activity":{"owner":"core","handler":"activity.materialize","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":"all-retained","expired_outcome":"activation_age_exceeded"}}}},"producer":{"room_send":{"room_kind":"updates","owner_type":"space","parent_type":"","room_subject":true}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"activity","pending_capabilities":[]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('activity','whiteboard.content.modified.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{document}','{"type":"object","allOf":[{"if":{"required":["authoring"],"properties":{"authoring":{"const":false}}},"else":{"not":{"anyOf":[{"required":["parent_set_kind"]},{"required":["parent_visibility"]}]}},"then":{"required":["parent_set_kind","parent_visibility"]}},{"if":{"required":["parent_set_kind"],"properties":{"parent_set_kind":{"const":"space"}}},"then":{"required":["scope_id","root_space_id"]},"else":{"not":{"anyOf":[{"required":["scope_id"]},{"required":["root_space_id"]}]}}}],"required":["attribution","authoring","occurred_at","refs","subject_id"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"scope_id":{"type":"string","format":"uuid"},"authoring":{"type":"boolean"},"subject_id":{"type":"string","format":"uuid"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"},"root_space_id":{"type":"string","format":"uuid"},"parent_set_kind":{"type":"string","minLength":1},"parent_visibility":{"type":"string","minLength":1}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"cmd/collaboration room save: SaveCollaborationDocument (the editor''s attribution and refs)","activity":{"fields":{"root":["root_space_id"],"actor":["attribution","effective"],"scope":["scope_id"],"subject":["subject_id"],"initiator":["attribution","initiator"],"occurred_at":["occurred_at"]},"subject":{"source":"modified contribution whiteboard document","entity_types":["document"]},"contract":"event_time_v1","selection":{"authoring":false,"parent_set_kind":"space","parent_visibility":"published"},"binding_ref":"platform.activity_materialization","legacy_kind":"whiteboard-content-modified","legacy_emitter":"server@6e4b18140~1:services/whiteboard-integration/whiteboard.integration.service.ts:191-207 -> activity.adapter.ts:302-333 (callout by contribution or framing, :616-652), fed by whiteboard-collaboration-service d8c7fa1 utils/handlers.ts:124-139 (first broadcast of each collaborator socket)","emitting_intent":"whiteboardContentModified: the first content change of a collaborator connection, in the transaction of the first save attempt carrying it, attributed to the editor, at most once; the route whose aggregate is the saved whiteboard; a contribution whiteboard, its callout published","legacy_resource":{"kind":"whiteboard","evidence":"server@166037e4:services/adapters/activity-adapter/activity.adapter.ts:320","crosswalk":"document"}},"bindings":{"activity":{"owner":"core","handler":"activity.materialize","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":"all-retained","expired_outcome":"activation_age_exceeded"}}}},"producer":{"route":{"match":{"entity_type":"post","parent_type":"post","document_role":"content","document_type":"excalidraw"},"intent":"whiteboardContentModified","aggregate":"document"},"fact_fields":{"scope_id":{"when":{"authoring":false,"parent_set_kind":"space"},"source":"scope_id"},"authoring":{"source":"authoring"},"subject_id":{"source":"subject_id"},"root_space_id":{"when":{"authoring":false,"parent_set_kind":"space"},"source":"root_space_id"},"parent_visibility":{"when":{"authoring":false},"source":"parent_visibility"},"parent_set_kind":{"when":{"authoring":false},"source":"parent_set_kind"}}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"activity","pending_capabilities":[]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('activity','whiteboard.framing.content.modified.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{document}','{"type":"object","allOf":[{"if":{"required":["authoring"],"properties":{"authoring":{"const":false}}},"else":{"not":{"anyOf":[{"required":["parent_set_kind"]},{"required":["parent_visibility"]}]}},"then":{"required":["parent_set_kind","parent_visibility"]}},{"if":{"required":["parent_set_kind"],"properties":{"parent_set_kind":{"const":"space"}}},"then":{"required":["scope_id","root_space_id"]},"else":{"not":{"anyOf":[{"required":["scope_id"]},{"required":["root_space_id"]}]}}}],"required":["attribution","authoring","occurred_at","refs","subject_id"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"scope_id":{"type":"string","format":"uuid"},"authoring":{"type":"boolean"},"subject_id":{"type":"string","format":"uuid"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"},"root_space_id":{"type":"string","format":"uuid"},"parent_set_kind":{"type":"string","minLength":1},"parent_visibility":{"type":"string","minLength":1}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"cmd/collaboration room save: SaveCollaborationDocument (the editor''s attribution and refs)","activity":{"fields":{"root":["root_space_id"],"actor":["attribution","effective"],"scope":["scope_id"],"subject":["subject_id"],"initiator":["attribution","initiator"],"occurred_at":["occurred_at"]},"subject":{"source":"modified framing whiteboard document","entity_types":["document"]},"contract":"event_time_v1","selection":{"authoring":false,"parent_set_kind":"space","parent_visibility":"published"},"binding_ref":"platform.activity_materialization","legacy_kind":"whiteboard-content-modified","legacy_emitter":"server@6e4b18140~1:services/whiteboard-integration/whiteboard.integration.service.ts:191-207 -> activity.adapter.ts:302-333 (callout by contribution or framing, :616-652), fed by whiteboard-collaboration-service d8c7fa1 utils/handlers.ts:124-139 (first broadcast of each collaborator socket)","emitting_intent":"whiteboardContentModified: the first content change of a collaborator connection, in the transaction of the first save attempt carrying it, attributed to the editor, at most once; the route whose aggregate is the saved whiteboard; a callout''s framing whiteboard, the callout published","legacy_resource":{"kind":"whiteboard","evidence":"server@166037e4:services/adapters/activity-adapter/activity.adapter.ts:320","crosswalk":"document"}},"bindings":{"activity":{"owner":"core","handler":"activity.materialize","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":"all-retained","expired_outcome":"activation_age_exceeded"}}}},"producer":{"route":{"match":{"entity_type":"post","parent_type":"space","document_role":"content","document_type":"excalidraw"},"intent":"whiteboardContentModified","aggregate":"document"},"fact_fields":{"scope_id":{"when":{"authoring":false,"parent_set_kind":"space"},"source":"scope_id"},"authoring":{"source":"authoring"},"subject_id":{"source":"subject_id"},"root_space_id":{"when":{"authoring":false,"parent_set_kind":"space"},"source":"root_space_id"},"parent_visibility":{"when":{"authoring":false},"source":"post_status"},"parent_set_kind":{"when":{"authoring":false},"source":"parent_set_kind"}}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"activity","pending_capabilities":[]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('activity','whiteboard.created.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{document}','{"type":"object","allOf":[{"if":{"required":["authoring"],"properties":{"authoring":{"const":false}}},"else":{"not":{"anyOf":[{"required":["parent_set_kind"]},{"required":["parent_visibility"]}]}},"then":{"required":["parent_set_kind","parent_visibility"]}},{"if":{"required":["parent_set_kind"],"properties":{"parent_set_kind":{"const":"space"}}},"then":{"required":["scope_id","root_space_id"]},"else":{"not":{"anyOf":[{"required":["scope_id"]},{"required":["root_space_id"]}]}}}],"required":["attribution","authoring","occurred_at","refs","subject_id"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"scope_id":{"type":"string","format":"uuid"},"authoring":{"type":"boolean"},"subject_id":{"type":"string","format":"uuid"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"},"root_space_id":{"type":"string","format":"uuid"},"parent_set_kind":{"type":"string","minLength":1},"parent_visibility":{"type":"string","minLength":1}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"slice05a.activity_intent","activity":{"fields":{"root":["root_space_id"],"actor":["attribution","effective"],"scope":["scope_id"],"subject":["subject_id"],"initiator":["attribution","initiator"],"occurred_at":["occurred_at"]},"subject":{"source":"created whiteboard document","entity_types":["document"]},"contract":"event_time_v1","selection":{"authoring":false,"parent_set_kind":"space","parent_visibility":"published"},"binding_ref":"platform.activity_materialization","legacy_kind":"whiteboard-created","legacy_emitter":"server@166037e4:domain/collaboration/callout/callout.resolver.mutations.ts:692-748,957-970","emitting_intent":"createPost; successful whiteboard contribution creation/adoption in the post-intent transaction","legacy_resource":{"kind":"whiteboard","evidence":"server@166037e4:services/adapters/activity-adapter/activity.adapter.ts:264","crosswalk":"document"}},"bindings":{"activity":{"owner":"core","handler":"activity.materialize","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":"all-retained","expired_outcome":"activation_age_exceeded"}}}},"producer":{"route":{"match":{"post_kind":"document","entity_type":"post","parent_type":"post","document_role":"content","document_type":"excalidraw"},"intent":"createPost","aggregate":"document"},"fact_fields":{"refs":{"source":"refs"},"scope_id":{"when":{"authoring":false,"parent_set_kind":"space"},"source":"scope_id"},"authoring":{"source":"authoring"},"subject_id":{"source":"subject_id"},"attribution":{"source":"attribution"},"root_space_id":{"when":{"authoring":false,"parent_set_kind":"space"},"source":"root_space_id"},"parent_visibility":{"when":{"authoring":false},"source":"parent_visibility"},"parent_set_kind":{"when":{"authoring":false},"source":"parent_set_kind"}}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"activity","pending_capabilities":[]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('attribute_type_settings','core/agent_initial_state','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('attribute_type_settings','core/assignee','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('attribute_type_settings','core/assistant_capabilities','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('attribute_type_settings','core/capabilities','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('attribute_type_settings','core/classification','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","allOf":[{"if":{"required":["selection"],"properties":{"selection":{"const":"one"}}},"then":{"properties":{"max":{"const":1}}}}],"properties":{"max":{"type":["integer","null"],"default":null,"minimum":1},"order":{"type":"integer"},"visible":{"type":"boolean","default":true},"selection":{"enum":["one","many"],"default":"many"},"display_label":{"type":"string"}},"additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('attribute_type_settings','core/event_type','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('attribute_type_settings','core/keywords','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('attribute_type_settings','core/poll_option','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","properties":{"max":{"type":"integer","default":1,"minimum":0},"min":{"type":"integer","default":1,"minimum":1},"status":{"enum":["open","closed"],"default":"open"},"deadline":{"type":["string","null"],"format":"date-time"},"question":{"type":"string","default":""},"allow_add":{"type":"boolean","default":false},"results_detail":{"enum":["percentage","count","full"],"default":"full"},"results_visibility":{"enum":["hidden","total-only","visible"],"default":"visible"}},"additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('attribute_type_settings','core/reaction','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('attribute_type_settings','core/search_categories','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('attribute_type_settings','core/sidebar_widget','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('attribute_type_settings','core/skills','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('attribute_type_settings','core/stage','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","properties":{"max":{"type":["integer","null"],"minimum":1},"min":{"type":"integer","minimum":1,"default":1},"description":{"type":"string"},"display_name":{"type":"string"},"protected_first":{"type":"integer","minimum":0}},"additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('attribute_type_settings','core/tags','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('authz','allow_callouts','setting',DEFAULT,DEFAULT,DEFAULT,'{space,knowledge_base}',DEFAULT,'value',DEFAULT,'{}','allow_callouts',DEFAULT,'f',DEFAULT,DEFAULT),
 ('authz','allow_guests','setting',DEFAULT,DEFAULT,DEFAULT,'{space}',DEFAULT,'value',DEFAULT,'{}','allow_guests',DEFAULT,'f',DEFAULT,DEFAULT),
 ('authz','allow_platform_support_as_admin','setting',DEFAULT,DEFAULT,DEFAULT,'{space}',DEFAULT,'value',DEFAULT,'{}','allow_platform_support_as_admin',DEFAULT,'f',DEFAULT,DEFAULT),
 ('authz','allow_subspaces','setting',DEFAULT,DEFAULT,DEFAULT,'{space}',DEFAULT,'value',DEFAULT,'{}','allow_subspaces',DEFAULT,'f',DEFAULT,DEFAULT),
 ('authz','comments_enabled','setting',DEFAULT,DEFAULT,DEFAULT,'{post}',DEFAULT,'value',DEFAULT,'{}','comments_enabled',DEFAULT,'f',DEFAULT,DEFAULT),
 ('authz','content_update','setting',DEFAULT,DEFAULT,DEFAULT,'{document}',DEFAULT,'value',DEFAULT,'{}','content_update','{"(string,,,owner)","(string,,,admins)","(string,,,contributors)"}','f',DEFAULT,DEFAULT),
 ('authz','contents_visible','setting',DEFAULT,DEFAULT,DEFAULT,'{knowledge_base}',DEFAULT,'value',DEFAULT,'{}','contents_visible',DEFAULT,'f',DEFAULT,DEFAULT),
 ('authz','discussion_privacy','setting',DEFAULT,DEFAULT,DEFAULT,'{post}',DEFAULT,'value',DEFAULT,'{}','discussion_privacy','{"(string,,,public)","(string,,,authenticated)","(string,,,author)"}','f',DEFAULT,DEFAULT),
 ('authz','draft_filter','setting',DEFAULT,DEFAULT,DEFAULT,'{post}',DEFAULT,'value',DEFAULT,'{}','draft_filter','{"(string,,,draft)","(string,,,published)","(string,,,archived)"}','f',DEFAULT,DEFAULT),
 ('authz','inherit_membership','setting',DEFAULT,DEFAULT,DEFAULT,'{space}',DEFAULT,'value',DEFAULT,'{}','inherit_membership',DEFAULT,'f',DEFAULT,DEFAULT),
 ('authz','lifecycle_state','setting',DEFAULT,DEFAULT,DEFAULT,'{membership_request}',DEFAULT,'value',DEFAULT,'{}','lifecycle_state','{"(string,,,accepted)","(string,,,accepting)","(string,,,approved)","(string,,,approving)","(string,,,archived)","(string,,,cancelled)","(string,,,invited)","(string,,,new)","(string,,,open)","(string,,,rejected)"}','f',DEFAULT,DEFAULT),
 ('authz','membership_policy','setting',DEFAULT,DEFAULT,DEFAULT,'{space}',DEFAULT,'value',DEFAULT,'{}','membership_policy','{"(string,,,open)","(string,,,applications)","(string,,,invitations)"}','f',DEFAULT,DEFAULT),
 ('authz','parent_rights_policy','setting',DEFAULT,DEFAULT,DEFAULT,'{space}',DEFAULT,'value',DEFAULT,'{}','parent_rights_policy','{"(string,,,inherit)","(string,,,closed)","(string,,,registered)"}','f',DEFAULT,DEFAULT),
 ('authz','response_readers','setting',DEFAULT,DEFAULT,DEFAULT,'{post}',DEFAULT,'value',DEFAULT,'{}','response_readers','{"(string,,,admin)","(string,,,member)"}','f',DEFAULT,DEFAULT),
 ('authz','subspace_invites','setting',DEFAULT,DEFAULT,DEFAULT,'{space}',DEFAULT,'value',DEFAULT,'{}','subspace_invites',DEFAULT,'f',DEFAULT,DEFAULT),
 ('authz','visibility','setting',DEFAULT,DEFAULT,DEFAULT,'{space}',DEFAULT,'value',DEFAULT,'{}','visibility','{"(string,,,active)","(string,,,demo)","(string,,,archived)","(string,,,inactive)"}','f',DEFAULT,DEFAULT),
 ('authz','who_may_read','setting',DEFAULT,DEFAULT,DEFAULT,'{virtual_contributor}',DEFAULT,'value',DEFAULT,'{}','who_may_read','{"(string,,,everyone)","(string,,,host_community)","(string,,,admins_only)"}','f',DEFAULT,DEFAULT),
 ('collab','reset.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["document_id","expected_version","fingerprint","engine","doc_type","artifact","assets","authoring"],"properties":{"assets":{"type":"object","propertyNames":{"type":"string","pattern":"^[0-9a-f]{64}$"},"additionalProperties":{"type":"string","pattern":"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"}},"engine":{"enum":["yjs","wopi"]},"artifact":{"anyOf":[{"type":"null"},{"type":"object","required":["file_id","digest","format","format_version"],"properties":{"digest":{"type":"string","pattern":"^[0-9a-f]{64}$"},"format":{"type":"string","pattern":"^[a-z0-9._/+-]+$"},"file_id":{"type":"string","pattern":"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"},"format_version":{"type":"integer","minimum":1}},"additionalProperties":false}]},"doc_type":{"enum":["excalidraw","richtext","office_text","office_sheet","office_slides","office_drawing","pdf"]},"authoring":{"type":"boolean"},"document_id":{"type":"string","pattern":"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"},"fingerprint":{"type":"string","pattern":"^[0-9a-f]{64}$"},"expected_version":{"type":"integer","minimum":0}},"additionalProperties":false}','payload',DEFAULT,'{"class":"command","owner":"collab","replay":{"enabled":false,"identity":"original_outbox_and_destination_operation","requires":"document_init_receipt"},"bindings":{},"producer":{},"retention":{"until":"terminal_outcome","age_expiry":true,"published_max_age_seconds":604800},"destination":"collab_documents","initialization":{"engine":"yjs","artifact":"optional","requires_empty":false},"template_scope":"construction"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('collab','seed.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["document_id","expected_version","fingerprint","engine","doc_type","artifact","assets","authoring"],"properties":{"assets":{"type":"object","propertyNames":{"type":"string","pattern":"^[0-9a-f]{64}$"},"additionalProperties":{"type":"string","pattern":"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"}},"engine":{"enum":["yjs","wopi"]},"artifact":{"anyOf":[{"type":"null"},{"type":"object","required":["file_id","digest","format","format_version"],"properties":{"digest":{"type":"string","pattern":"^[0-9a-f]{64}$"},"format":{"type":"string","pattern":"^[a-z0-9._/+-]+$"},"file_id":{"type":"string","pattern":"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"},"format_version":{"type":"integer","minimum":1}},"additionalProperties":false}]},"doc_type":{"enum":["excalidraw","richtext","office_text","office_sheet","office_slides","office_drawing","pdf"]},"authoring":{"type":"boolean"},"document_id":{"type":"string","pattern":"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"},"fingerprint":{"type":"string","pattern":"^[0-9a-f]{64}$"},"expected_version":{"type":"integer","minimum":0}},"additionalProperties":false}','payload',DEFAULT,'{"class":"command","owner":"collab","replay":{"enabled":false,"identity":"original_outbox_and_destination_operation","requires":"document_init_receipt"},"bindings":{},"producer":{},"retention":{"until":"terminal_outcome","age_expiry":true,"published_max_age_seconds":604800},"destination":"collab_documents","initialization":{"engine":"yjs","artifact":"optional","requires_empty":true},"template_scope":"construction"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('contact','message.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{user,organization}','{"type":"object","required":["message_id","recipient_id","sender_id","attribution","refs","actor_facts"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"sender_id":{"type":"string","format":"uuid"},"message_id":{"type":"string","format":"uuid"},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["display_name","handle","actor_type"],"properties":{"handle":{"type":["string","null"]},"actor_type":{"type":"string","minLength":1},"display_name":{"type":"string"}},"additionalProperties":false}},"on_behalf_of":{"type":"string","format":"uuid"},"recipient_id":{"type":"string","format":"uuid"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":true},"source":"w7b.contact_message","bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":true}},"producer":{"fact_fields":{}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"pending_capabilities":[]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','agent_initial_state','choice_set',DEFAULT,DEFAULT,DEFAULT,'{platform}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{"mode":"closed","clone":false,"internal":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','application_form','section',DEFAULT,DEFAULT,DEFAULT,'{space,organization,platform}','{"type":"object","required":["description","questions"],"properties":{"questions":{"type":"array","items":{"type":"object","required":["question","explanation","required","max_length","sort_order"],"properties":{"question":{"type":"string","maxLength":512},"required":{"type":"boolean"},"max_length":{"type":"integer","maximum":512,"minimum":0},"sort_order":{"type":"number"},"explanation":{"type":"string","maxLength":512}},"additionalProperties":false}},"description":{"type":"string"}},"additionalProperties":false}','value',DEFAULT,'{"clone":false}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','assignee','choice_set',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{"mode":"closed","aggregate":"list","per_actor":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','assistant_capabilities','choice_set',DEFAULT,DEFAULT,DEFAULT,'{platform}','{"type":"object","properties":{"display_name":{"type":"string","minLength":1},"kind":{"enum":["READ","WRITE_ADDITIVE","WRITE_DESTRUCTIVE"]}},"required":["display_name","kind"],"additionalProperties":false}','value',DEFAULT,'{"mode":"closed"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','capabilities','choice_set',DEFAULT,DEFAULT,DEFAULT,'{organization,virtual_contributor}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{"mode":"open","normalization":{"key":"trim-collapse-NFC-casefold","display":"first_entered"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','classification','choice_set',DEFAULT,DEFAULT,DEFAULT,'{space,template}','{"type":"object","properties":{"colour":{"type":"string"},"labels":{"type":"object","additionalProperties":{"type":"object","properties":{"label":{"type":"string"},"description":{"type":"string"}}}}},"additionalProperties":false}','value',DEFAULT,'{"mode":"closed","clone":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','comment_reply','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"messages","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":false,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["chat.message.changed.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','delegation_grant','actor_state',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{}',DEFAULT,DEFAULT,'t','true',DEFAULT),
 ('core','document_init_receipt','setting',DEFAULT,DEFAULT,DEFAULT,'{document}','{"type":"object","required":["expected_version","fingerprint"],"properties":{"fingerprint":{"type":"string","pattern":"^[0-9a-f]{64}$"},"expected_version":{"type":"integer","minimum":0}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"internal":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','email_contact','setting',DEFAULT,DEFAULT,DEFAULT,'{user}','{"type":"boolean"}','value',DEFAULT,'{}','email_contact',DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','event_type','choice_set',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{"mode":"closed","clone":true,"cardinality":{"max":1}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','form_answers','section',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"array","items":{"type":"object","allOf":[{"if":{"properties":{"type":{"enum":["short_text","long_text"]}}},"else":{"not":{"required":["text"]},"required":["selectedOptions"]},"then":{"not":{"required":["selectedOptions"]},"required":["text"]}}],"required":["questionID","prompt","type"],"properties":{"text":{"type":"string"},"type":{"enum":["short_text","long_text","single_choice","multiple_choice"]},"prompt":{"type":"string"},"questionID":{"type":"string","format":"uuid"},"selectedOptions":{"type":"array","items":{"type":"object","required":["id","label"],"properties":{"id":{"type":"string","format":"uuid"},"label":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false}}','value','READ','{"clone":false,"privileges":{"write":"UPDATE"},"input_schema_ref":{"name":"form_answers_input","namespace":"core"}}',DEFAULT,DEFAULT,'f',DEFAULT,'{form_response}'),
 ('core','form_answers_input','setting',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"array","items":{"not":{"required":["text","selectedOptionIDs"]},"type":"object","required":["questionID"],"properties":{"text":{"type":"string"},"questionID":{"type":"string","format":"uuid"},"selectedOptionIDs":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false}}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','forum_discussion','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"platform","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":false,"email":true,"inapp":false},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["forum.discussion.created.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','guidelines','section',DEFAULT,DEFAULT,DEFAULT,'{space,template}',DEFAULT,'value',DEFAULT,'{"clone":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','innovation_hub_settings','setting',DEFAULT,DEFAULT,DEFAULT,'{innovation_hub}','{"type":"object","required":["type"],"properties":{"type":{"enum":["list","visibility"]},"status_filter":{"type":"array","uniqueItems":true,"items":{"enum":["active","archived","demo","inactive"]}}},"additionalProperties":false}','value','READ','{"privileges":{"write":"UPDATE"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','identity_email_changed_new_address','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":["email"],"category":"platform","channels":["email"],"debounce":{"email":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"email":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','identity_email_changed_old_address','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":["email"],"category":"platform","channels":["email"],"debounce":{"email":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"email":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','invitation_received','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_member","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["membership.requested.v1"],"source_privilege":"READ_META"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','keywords','choice_set',DEFAULT,DEFAULT,DEFAULT,'{user,organization,virtual_contributor}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{"mode":"open","normalization":{"key":"trim-collapse-NFC-casefold","display":"first_entered"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','knowledge_description','setting',DEFAULT,DEFAULT,DEFAULT,'{virtual_contributor}','{"type":"string"}','value','READ','{"privileges":{"write":"UPDATE"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','matrix_device','actor_state',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["requester","provider_subject","consent_request_id","client_id","state","bound_at"],"properties":{"state":{"enum":["claiming","live","revoked"]},"bound_at":{"type":"string","format":"date-time"},"client_id":{"type":"string","minLength":1},"requester":{"type":"string","format":"uuid"},"provider_subject":{"type":"string","format":"uuid"},"consent_request_id":{"type":"string","format":"uuid","pattern":"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"keyed":true,"parking":{"patch":{"state":"revoked"},"retain":true},"internal":true,"lifecycle":{"deletable":false,"immutable":["requester","provider_subject","consent_request_id","client_id","bound_at"],"transitions":{"live":["revoked"],"revoked":[],"claiming":["live","revoked"]}},"self_keyed":true}',DEFAULT,DEFAULT,'t',DEFAULT,DEFAULT),
 ('core','member_joined','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_admin","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["member.joined.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','membership_answers','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"array","items":{"type":"object","required":["question","value","sort_order"],"properties":{"value":{"type":"string"},"question":{"type":"string"},"sort_order":{"type":"number"}},"additionalProperties":false},"description":"At most one answer per (question, sort_order)."}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','membership_requested','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_admin","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["membership.requested.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','mention','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"messages","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["chat.message.changed.v1","chat.message.text.changed.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','message_received','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"messages","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["contact.message.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','notification_badge_opened','actor_state',DEFAULT,DEFAULT,DEFAULT,'{user}','{"type":"null"}','value',DEFAULT,'{"clone":false,"internal":true,"self_keyed":true}',DEFAULT,DEFAULT,'t',DEFAULT,DEFAULT),
 ('core','notification_debounce','actor_state',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","properties":{"pending_outbox_id":{"type":["integer","null"]},"first_pending_at":{"type":["string","null"],"format":"date-time"},"last_sent_at":{"type":["string","null"],"format":"date-time"},"quiet_until":{"type":["string","null"],"format":"date-time"}},"additionalProperties":false}','value',DEFAULT,'{"keyed":true,"self_keyed":true,"internal":true,"clone":false}',DEFAULT,DEFAULT,'t',DEFAULT,DEFAULT),
 ('core','office_draft_origin','setting',DEFAULT,DEFAULT,DEFAULT,'{document}','{"enum":["created","uploaded"]}','value',DEFAULT,'{"clone":false,"internal":true,"privileges":{"write":"internal"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','org_settings','setting',DEFAULT,DEFAULT,DEFAULT,'{organization}','{"type":"object","properties":{"membership":{"type":"object","default":{},"properties":{"allow_space_invitations":{"type":"boolean","default":true}},"additionalProperties":false},"allow_domain_join":{"type":"boolean","default":false},"allow_applications":{"type":"boolean","default":true},"contribution_roles_publicly_visible":{"type":"boolean","default":true},"security":{"type":"object","default":{},"readOnly":true,"properties":{"second_factor_required":{"type":"boolean","default":false},"second_factor_required_since":{"type":["string","null"],"default":null,"format":"date-time"}},"additionalProperties":false}},"additionalProperties":false}','value','UPDATE','{"privileges":{"write":"UPDATE"},"second_factor_roles":["owner","admin","associate"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','organization_admin_associate_invitation_response','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"organization","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["membership.decided.v1"],"source_privilege":"GRANT"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','organization_admin_associate_joined','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"organization","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["member.joined.v1"],"source_privilege":"GRANT"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','organization_associate_application','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"organization","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":true,"channels_by_actor_kind":{"guest":[]},"source_kinds":["membership.requested.v1"],"source_privilege":"GRANT"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','organization_contact','setting',DEFAULT,DEFAULT,DEFAULT,'{organization}','{"type":"string","enum":["any_registered","shares_space","nobody"]}','value',DEFAULT,'{"privileges":{"write":"UPDATE"}}','contact',DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','organization_invited_to_space','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"organization","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":true,"channels_by_actor_kind":{"guest":[]},"source_kinds":["membership.requested.v1","member.joined.v1"],"source_privilege":"READ_META"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','organization_mention','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"messages","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["chat.message.changed.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','organization_message','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"storage":"message","category":"messages","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"contact_policy":{"modes":["any_registered","shares_space","nobody"],"default":"any_registered","sender_roles":["member","lead","admin"],"hosting_roles":["owner"],"organization_roles":["member","lead"],"hosting_membership_scope":"subtree"},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["contact.message.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','organization_message_sender','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"messages","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["contact.message.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','password_changed','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":["email"],"category":"platform","channels":["email"],"debounce":{"email":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"email":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["identity.password_changed.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','second_factor_changed','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":["email"],"category":"platform","channels":["email"],"debounce":{"email":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"email":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["identity.second_factor_changed.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','organization_associate_invitation_user_platform','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":["email"],"category":"platform","channels":["email"],"debounce":{"email":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"email":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','space_community_invitation_user_platform','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":["email"],"category":"platform","channels":["email"],"debounce":{"email":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"email":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','template_defaults_cleared','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":["inapp"],"category":"platform","channels":["inapp"],"debounce":{"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["template.defaults_cleared.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','platform_admin_space_created','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"platform","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":false,"email":true,"inapp":false},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["space.created.v1"],"source_privilege":"READ_META"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','platform_admin_user_email_changed','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"platform","channels":["email"],"debounce":{"email":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"email":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["identity.email_changed.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','platform_admin_user_global_role_changed','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"platform","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":false,"email":true,"inapp":false},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["platform.role.changed.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','platform_admin_user_profile_created','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"platform","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":false,"email":true,"inapp":false},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["identity.registered.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','platform_admin_user_profile_removed','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"platform","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":false,"email":true,"inapp":false},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["identity.user_profile_removed.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','platform_forum_discussion_comment','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"platform","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["chat.message.changed.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','platform_settings','setting',DEFAULT,DEFAULT,DEFAULT,'{platform}','{"type":"object","properties":{"iframe_allowlist":{"type":"array","uniqueItems":true,"items":{"type":"string"}},"notificationEmailBlacklist":{"type":"array","uniqueItems":true,"maxItems":250,"items":{"type":"string"}},"logo":{"type":"string","maxLength":64},"security":{"type":"object","readOnly":true,"properties":{"second_factor_required_for_platform_roles":{"type":"boolean","default":false},"second_factor_required_for_platform_roles_since":{"type":["string","null"],"format":"date-time"}},"additionalProperties":false}},"additionalProperties":false}','value',DEFAULT,'{"privileges":{"write":"PLATFORM_SETTINGS_ADMIN"},"second_factor_roles":["audit-reader","content-full-access","license-manager","operations-admin","resource-admin","roles-admin","settings-admin","spaces-reader","support","users-admin"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','poll_option','choice_set',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{"mode":"closed","clone":true,"ordered":true,"realtime":{"route":"space_room","scope":"entity"},"aggregate":"count","per_actor":true,"instance_name":"default"}',DEFAULT,DEFAULT,'f',DEFAULT,'{poll}'),
 ('core','post_published','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_member","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["post.published.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','preview_settings','setting',DEFAULT,DEFAULT,DEFAULT,'{document}','{"type":"object","required":["mode"],"properties":{"mode":{"enum":["auto","custom","fixed"]},"coordinates":{"oneOf":[{"type":"null"},{"type":"object","required":["x","y","width","height"],"properties":{"x":{"type":"number"},"y":{"type":"number"},"width":{"type":"number"},"height":{"type":"number"}}}]}}}','value',DEFAULT,'{"privileges":{"write":"UPDATE"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','purpose','section',DEFAULT,DEFAULT,DEFAULT,'{space}','{"type":"object","required":["why","who"],"properties":{"who":{"type":["string","null"]},"why":{"type":["string","null"]}},"additionalProperties":false}','value','READ_META','{"clone":true,"privileges":{"write":"UPDATE"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','reaction','choice_set',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{"mode":"closed","realtime":{"route":"space_room","scope":"entity"},"aggregate":"count","per_actor":true,"cardinality":{"max":1}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','read_watermark','actor_state',DEFAULT,DEFAULT,DEFAULT,'{platform,space,room}','{"type":"object","properties":{"messages":{"type":"object","required":["created_at","id"],"properties":{"id":{"type":"string","format":"uuid"},"created_at":{"type":"string","format":"date-time","pattern":"Z$"}},"additionalProperties":false},"platform":{"type":"object","required":["created_at","id"],"properties":{"id":{"type":"string","format":"uuid"},"created_at":{"type":"string","format":"date-time","pattern":"Z$"}},"additionalProperties":false},"space_admin":{"type":"object","required":["created_at","id"],"properties":{"id":{"type":"string","format":"uuid"},"created_at":{"type":"string","format":"date-time","pattern":"Z$"}},"additionalProperties":false},"organization":{"type":"object","required":["created_at","id"],"properties":{"id":{"type":"string","format":"uuid"},"created_at":{"type":"string","format":"date-time","pattern":"Z$"}},"additionalProperties":false},"space_member":{"type":"object","required":["created_at","id"],"properties":{"id":{"type":"string","format":"uuid"},"created_at":{"type":"string","format":"date-time","pattern":"Z$"}},"additionalProperties":false},"virtual_contributor":{"type":"object","required":["created_at","id"],"properties":{"id":{"type":"string","format":"uuid"},"created_at":{"type":"string","format":"date-time","pattern":"Z$"}},"additionalProperties":false}},"additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','response_default','section',DEFAULT,DEFAULT,DEFAULT,'{template}','{"type":"string","pattern":"[^\\p{Z}\\t-\\r\\x{85}]"}','value',DEFAULT,'{"clone":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','response_received','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_member","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":false,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["post.response.created.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','search_categories','choice_set',DEFAULT,DEFAULT,DEFAULT,'{platform}','{"type":"object","properties":{"type_set":{"type":"array","items":{"type":"object","required":["entity_type","kinds","position"],"properties":{"kinds":{"type":"array","items":{"type":"string"}},"position":{"enum":["any","callout","response"]},"entity_type":{"enum":["space","post","document","user","organization"]}},"additionalProperties":false}}},"additionalProperties":false}','value',DEFAULT,'{"mode":"closed","clone":false,"internal":true,"instance_name":"default"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','service_profile','setting',DEFAULT,DEFAULT,DEFAULT,'{user}','{"type":"boolean"}','value','SET_SERVICE_PROFILE','{"clone":false,"privileges":{"write":"SET_SERVICE_PROFILE"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','sidebar_widget','choice_set',DEFAULT,DEFAULT,DEFAULT,'{platform}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{"mode":"closed","instance_name":"default"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','signup_welcome','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":["inapp","email","push"],"category":"platform","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["identity.email_verified.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','skills','choice_set',DEFAULT,DEFAULT,DEFAULT,'{user}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{"mode":"open","normalization":{"key":"trim-collapse-NFC-casefold","display":"first_entered"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','space_admin_collaboration_callout_contribution_created','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_admin","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":false,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["post.response.created.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','space_admin_collaboration_callout_form_response_received','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_admin","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["post.response.created.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','space_admin_community_invitation_response','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_admin","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["membership.decided.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','space_admin_user_email_changed','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_admin","channels":["email"],"debounce":{"email":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"email":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["identity.email_changed.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','space_collaboration_callout_comment','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_member","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":false,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["chat.message.changed.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','space_collaboration_callout_post_contribution_comment','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_member","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":false,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["chat.message.changed.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','space_collaboration_callout_reaction','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_member","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"leading","quiet":300},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":false,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["post.reaction_added.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','space_collaboration_poll_modified_on_poll_i_voted_on','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_member","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":false,"email":false,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["post.poll_edited.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','space_collaboration_poll_vote_affected_by_option_change','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_member","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":false,"email":false,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["post.poll_edited.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','space_collaboration_poll_vote_cast_on_own_poll','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_member","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":false,"email":false,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["post.poll_voted.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','space_collaboration_poll_vote_cast_on_poll_i_voted_on','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_member","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":false,"email":false,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["post.poll_voted.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','space_communication_updates','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_member","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["chat.message.changed.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','space_community_calendar_events','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_member","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["chat.message.changed.v1","activity.calendar.event.created.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','space_settings','setting',DEFAULT,DEFAULT,DEFAULT,'{space}','{"type":"object","properties":{"form":{"type":"object"},"limits":{"type":"object"},"sort_mode":{"enum":["custom","alphabetical"],"default":"alphabetical"},"permissions":{"type":"object","default":{},"properties":{"inherit_audience":{"type":"boolean"},"members_video_call":{"type":"boolean","default":false}},"additionalProperties":false},"subspace_sidebar":{"type":"array","items":{"enum":["about","activity","addUser","applicationButton","community","contactLeads","createPost","createSubspace","events","guidelines","index","intent","search","subspaceLinks","updates","virtualContributors"],"type":"string"},"maxItems":20,"uniqueItems":true},"video_call_room_id":{"type":"string","clone":false,"format":"uuid","readOnly":true},"events_from_subspaces":{"type":"boolean","default":true},"user_information_visibility":{"enum":["members","space"],"default":"space"}},"additionalProperties":false}','value','READ_META','{"clone":true,"storage":true,"privileges":{"write":"UPDATE"},"reference_paths":[{"kind":"id","path":"video_call_room_id"}]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','stage','choice_set',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","properties":{"labels":{"type":"object","additionalProperties":{"type":"object","properties":{"label":{"type":"string"},"description":{"type":"string"}}}},"layout":{"enum":["list","grid","board","calendar"]},"is_done":{"type":"boolean"},"sidebar":{"type":"array","items":{"enum":["about","activity","addUser","applicationButton","community","contactLeads","createPost","createSubspace","events","guidelines","index","intent","search","subspaceLinks","updates","virtualContributors"],"type":"string"},"maxItems":20,"uniqueItems":true},"visible":{"type":"boolean"},"protected":{"type":"boolean"},"wip_limit":{"type":["integer","null"],"minimum":0},"allow_new_posts":{"type":"boolean"},"show_publish_details":{"type":"boolean"},"description_display_mode":{"enum":["collapsed","expanded"]}},"additionalProperties":false}','value',DEFAULT,'{"mode":"closed","clone":true,"ordered":true,"cardinality":{"max":1,"min":1},"instance_name":"default"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','tags','choice_set',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","additionalProperties":false}','value','READ_META','{"mode":"open","clone":true,"cardinality":{"max":null},"normalization":{"key":"trim-collapse-NFC-casefold","display":"first_entered"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','user_contact','setting',DEFAULT,DEFAULT,DEFAULT,'{user}','{"type":"string","enum":["any_registered","nobody"]}','value',DEFAULT,'{"privileges":{"write":"UPDATE"}}','contact',DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','user_collaboration_callout_form_response_receipt','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"category":"space_member","channels":["email"],"defaults":{"email":true},"locked":["email"],"debounce":{"email":{"mode":"immediate","quiet":0,"max":0}},"source_kinds":["post.response.created.v1"],"channels_by_actor_kind":{"guest":[]}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','user_conversation_message_direct','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"messages","channels":["email"],"debounce":{"email":{"max":1800,"mode":"digest","quiet":300}},"defaults":{"email":false},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["chat.message.changed.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','user_conversation_call','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":["push"],"category":"messages","channels":["push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["chat.call.ringing.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','user_conversation_event','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":["push"],"category":"messages","channels":["push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["chat.message.changed.v1","chat.message.text.changed.v1","chat.receipt.advanced.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','user_conversation_message_group','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"messages","channels":["email"],"debounce":{"email":{"max":3600,"mode":"digest","quiet":1200}},"defaults":{"email":false},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["chat.message.changed.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','user_membership_organization_associate_application_decided','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"organization","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["membership.decided.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','user_membership_organization_associate_invitation_received','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"organization","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["membership.requested.v1"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','user_membership_space_community_joined','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"space_member","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["member.joined.v1","membership.decided.v1"],"source_privilege":"READ_META"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','user_settings','setting',DEFAULT,DEFAULT,DEFAULT,'{user}','{"type":"object","properties":{"language":{"enum":["en","nl","es","bg","de","fr"],"type":"string"},"dashboard":{"type":"object","default":{},"properties":{"activity_view":{"type":"boolean","default":true}},"additionalProperties":false},"home_space":{"type":"object","default":{},"allOf":[{"if":{"required":["auto_redirect"],"properties":{"auto_redirect":{"const":true}}},"then":{"required":["id"],"properties":{"id":{"type":"string","format":"uuid"}}}}],"properties":{"id":{"type":["string","null"],"format":"uuid"},"auto_redirect":{"type":"boolean","default":false}},"additionalProperties":false},"profile_visibility":{"enum":["public","registered","members"]},"notification_sounds":{"type":"object","default":{},"properties":{"in_app":{"type":"boolean","default":true},"chat_message":{"type":"boolean","default":true}},"additionalProperties":false},"language_offer_answered":{"type":"boolean","const":true},"contribution_roles_publicly_visible":{"type":"boolean","default":true}},"additionalProperties":false}','value','READ_USER_SETTINGS','{"privileges":{"write":"UPDATE"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','vc_invited','notification',DEFAULT,DEFAULT,DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{"locked":[],"category":"virtual_contributor","channels":["inapp","email","push"],"debounce":{"push":{"max":0,"mode":"immediate","quiet":0},"email":{"max":0,"mode":"immediate","quiet":0},"inapp":{"max":0,"mode":"immediate","quiet":0}},"defaults":{"push":true,"email":true,"inapp":true},"support_fallback":false,"channels_by_actor_kind":{"guest":[]},"source_kinds":["membership.requested.v1"],"source_privilege":"READ_META"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','vc_platform_settings','setting',DEFAULT,DEFAULT,DEFAULT,'{virtual_contributor}','{"type":"object","properties":{"prompt_graph_editing_enabled":{"type":"boolean"}},"additionalProperties":false}','value','READ','{"privileges":{"write":"PLATFORM_OPERATIONS_ADMIN"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core','vc_settings','setting',DEFAULT,DEFAULT,DEFAULT,'{virtual_contributor}','{"type":"object","properties":{"data_access_mode":{"enum":["none","space_profile","space_profile_and_contents"]},"interaction_modes":{"type":"array","items":{"enum":["discussion-tagging"]}}},"additionalProperties":false}','value','READ','{"privileges":{"write":"UPDATE"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core.link_role','bsky','link_role',DEFAULT,'(t,t,t,t)',DEFAULT,DEFAULT,DEFAULT,DEFAULT,DEFAULT,DEFAULT,DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core.link_role','cta','link_role',DEFAULT,'(t,t,t,t)',DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core.link_role','github','link_role',DEFAULT,'(t,t,t,t)',DEFAULT,DEFAULT,DEFAULT,DEFAULT,DEFAULT,DEFAULT,DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core.link_role','guidelines','link_role',DEFAULT,'(t,t,t,t)',DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core.link_role','item','link_role',DEFAULT,'(t,t,t,t)',DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core.link_role','linkedin','link_role',DEFAULT,'(t,t,t,t)',DEFAULT,DEFAULT,DEFAULT,DEFAULT,DEFAULT,DEFAULT,DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core.link_role','mxc','link_role','mxc','(f,f,f,f)',DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core.link_role','mxc_avatar','link_role','mxc_avatar','(f,f,f,f)',DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core.link_role','reference','link_role','reference','(t,t,t,t)',DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('core.link_role','website','link_role',DEFAULT,'(t,t,t,t)',DEFAULT,'{}',DEFAULT,'value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('document','office_created.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{document}','{"type":"object","required":["authoring","subject_id","occurred_at","attribution","refs","origin"],"properties":{"authoring":{"type":"boolean"},"occurred_at":{"type":"string","format":"date-time"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["actor_type"],"properties":{"actor_type":{"type":"string"},"display_name":{"type":"string"},"alkemio":{"type":"boolean"}},"additionalProperties":false}},"reporting":{"type":"object","required":["chain"],"properties":{"chain":{"type":["array","null"],"items":{"type":"object","required":["id","entity_type"],"properties":{"id":{"type":"string","format":"uuid"},"entity_type":{"type":"string"},"handle":{"type":"string"},"name":{"type":"string"},"post_kind":{"type":"string"},"state":{"type":"string"},"document_type":{"type":"string"},"room_kind":{"type":"string"},"poll_question":{"type":"string"},"form_title":{"type":"string"}},"additionalProperties":false}},"documents":{"type":"array","items":{"type":"object","required":["id","document_type"],"properties":{"id":{"type":"string","format":"uuid"},"document_type":{"type":"string"},"handle":{"type":"string"}},"additionalProperties":false}},"links":{"type":"array","items":{"type":"object","required":["id"],"properties":{"id":{"type":"string","format":"uuid"},"title":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false},"subject_id":{"type":"string","format":"uuid"},"origin":{"enum":["created","uploaded"]}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"document.create","bindings":{"reporting":{"owner":"core","handler":"reporting","class":"fact","template_scope":"product","replay":false,"deliver_new":true}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"documents"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('document','office_replaced.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{document}','{"type":"object","required":["authoring","subject_id","occurred_at","attribution","refs"],"properties":{"authoring":{"type":"boolean"},"occurred_at":{"type":"string","format":"date-time"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["actor_type"],"properties":{"actor_type":{"type":"string"},"display_name":{"type":"string"},"alkemio":{"type":"boolean"}},"additionalProperties":false}},"reporting":{"type":"object","required":["chain"],"properties":{"chain":{"type":["array","null"],"items":{"type":"object","required":["id","entity_type"],"properties":{"id":{"type":"string","format":"uuid"},"entity_type":{"type":"string"},"handle":{"type":"string"},"name":{"type":"string"},"post_kind":{"type":"string"},"state":{"type":"string"},"document_type":{"type":"string"},"room_kind":{"type":"string"},"poll_question":{"type":"string"},"form_title":{"type":"string"}},"additionalProperties":false}},"documents":{"type":"array","items":{"type":"object","required":["id","document_type"],"properties":{"id":{"type":"string","format":"uuid"},"document_type":{"type":"string"},"handle":{"type":"string"}},"additionalProperties":false}},"links":{"type":"array","items":{"type":"object","required":["id"],"properties":{"id":{"type":"string","format":"uuid"},"title":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false},"subject_id":{"type":"string","format":"uuid"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"file","replay":{"enabled":false},"source":"file.replace_content","bindings":{"reporting":{"owner":"core","handler":"reporting","class":"fact","template_scope":"product","replay":false,"deliver_new":true}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"documents"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('entity_reference.role','addressee','setting',DEFAULT,DEFAULT,DEFAULT,'{membership_request}',DEFAULT,'options',DEFAULT,'{"target_actors":true,"cardinality":{"min":0,"max":1},"privileges":{"write":"internal"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('entity_reference.role','host','setting',DEFAULT,DEFAULT,DEFAULT,'{space}',DEFAULT,'options',DEFAULT,'{"target_types":["account"],"cardinality":{"min":0,"max":1},"privileges":{"write":"internal"},"selected_reference":{"owner":"target_parent","field":"account","path":"account.id","target_field":"id"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('entity_reference.role','item','setting',DEFAULT,DEFAULT,DEFAULT,'{innovation_hub,post}',DEFAULT,'options',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('entity_reference.role','trusted_org','setting',DEFAULT,DEFAULT,DEFAULT,'{space}',DEFAULT,'options',DEFAULT,'{"target_types":["organization"],"privileges":{"write":"UPDATE"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('entity_type','post.response_policy','setting',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","properties":{"who":{"enum":["members","admins"]},"read":{"enum":["all","admins","own"]},"accept_new":{"type":"boolean"},"max_per_contributor":{"type":["integer","null"],"minimum":1},"comments_on_responses":{"type":"boolean","default":true},"allowed_document_types":{"type":"array","items":{"type":"string"},"minItems":1,"uniqueItems":true}},"additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('file','content_metadata','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["format","format_version"],"properties":{"format":{"type":"string","pattern":"^[a-z0-9._/+-]+$"},"format_version":{"type":"integer","minimum":1}},"additionalProperties":true}','value',DEFAULT,'{"clone":false,"internal":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('file','copy.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["document_id","expected_version","fingerprint","engine","doc_type","artifact","assets","authoring"],"properties":{"assets":{"type":"object","propertyNames":{"type":"string","pattern":"^[0-9a-f]{64}$"},"additionalProperties":{"type":"string","pattern":"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"}},"engine":{"enum":["yjs","wopi"]},"artifact":{"anyOf":[{"type":"null"},{"type":"object","required":["file_id","digest","format","format_version"],"properties":{"digest":{"type":"string","pattern":"^[0-9a-f]{64}$"},"format":{"type":"string","pattern":"^[a-z0-9._/+-]+$"},"file_id":{"type":"string","pattern":"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"},"format_version":{"type":"integer","minimum":1}},"additionalProperties":false}]},"doc_type":{"enum":["excalidraw","richtext","office_text","office_sheet","office_slides","office_drawing","pdf"]},"authoring":{"type":"boolean"},"document_id":{"type":"string","pattern":"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"},"fingerprint":{"type":"string","pattern":"^[0-9a-f]{64}$"},"expected_version":{"type":"integer","minimum":0}},"additionalProperties":false}','payload',DEFAULT,'{"class":"command","owner":"file","replay":{"enabled":false,"identity":"original_outbox_and_destination_operation","requires":"document_init_receipt"},"bindings":{},"producer":{},"retention":{"until":"terminal_outcome","age_expiry":true,"published_max_age_seconds":604800},"destination":"file_documents","initialization":{"engine":"wopi","artifact":"required","requires_empty":true},"template_scope":"construction"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('identity','deactivate.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["actor_id","provider","external_id","intent_audit_id","refs","authoring"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"maxItems":1,"minItems":1,"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"actor_id":{"type":"string","format":"uuid"},"provider":{"type":"string","minLength":1},"authoring":{"type":"boolean"},"external_id":{"type":"string","minLength":1},"intent_audit_id":{"type":"string","format":"uuid"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"command","owner":"core","replay":{"enabled":false},"source":"actor.lifecycle_intent","bindings":{"identity":{"owner":"core","handler":"identity.lifecycle","class":"command","template_scope":"product","replay":false}},"producer":{},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":null},"destination":"identity"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('identity','matrix_device.revoke.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{user}','{"type":"object","required":["device_id","client_id","consent_request_id","provider_subject"],"properties":{"device_id":{"type":"string","minLength":1},"client_id":{"type":"string","minLength":1},"consent_request_id":{"type":"string","format":"uuid"},"provider_subject":{"type":"string","format":"uuid"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"command","owner":"core","bindings":{"matrix-device-revocation":{"owner":"core","handler":"matrix-device-revocation","class":"command","template_scope":"product","replay":false}},"retention":{"published_max_age_seconds":604800}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('identity','delete.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["actor_id","provider","external_id","intent_audit_id","refs","authoring"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"maxItems":1,"minItems":1,"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"actor_id":{"type":"string","format":"uuid"},"provider":{"type":"string","minLength":1},"authoring":{"type":"boolean"},"external_id":{"type":"string","minLength":1},"intent_audit_id":{"type":"string","format":"uuid"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"command","owner":"core","replay":{"enabled":false},"source":"actor.lifecycle_intent","bindings":{"identity":{"owner":"core","handler":"identity.lifecycle","class":"command","template_scope":"product","replay":false}},"producer":{},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":null},"destination":"identity"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('identity','email_changed.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{user}','{"type":"object","required":["refs","actor_facts","correlation_id","approver","reason","authoring"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"}},"subjects":{"type":"array","items":{"type":"string","format":"uuid"}}},"additionalProperties":false},"reason":{"type":"string"},"approver":{"type":"object","required":["name","role"],"properties":{"name":{"type":"string"},"role":{"type":"string"},"organization":{"type":"string"}},"additionalProperties":false},"authoring":{"type":"boolean"},"actor_facts":{"type":"object","additionalProperties":{"type":"object","required":["old_email","new_email"],"properties":{"new_email":{"type":"string"},"old_email":{"type":"string"}},"additionalProperties":false}},"correlation_id":{"type":"string","format":"uuid"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":true},"source":"slice12b.email_completion","bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":true}},"pii_keys":["old_email","new_email"],"producer":{},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"identity"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('identity','email_verified.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{user}','{"type":"object","required":["refs","actor_facts","capture_position","authoring","became_verified"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"}},"subjects":{"type":"array","items":{"type":"string","format":"uuid"}}},"additionalProperties":false},"authoring":{"type":"boolean"},"actor_facts":{"type":"object","additionalProperties":false},"capture_position":{"type":"string","minLength":1},"became_verified":{"type":"boolean"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"slice14.identity_projection","bindings":{"invitation_claim":{"owner":"core","handler":"membership.invitation_claim","class":"fact","template_scope":"product","replay":false},"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false}},"producer":{},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"identity"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('identity','password_changed.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{user}','{"type":"object","required":["refs","actor_facts","capture_position","authoring"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"}},"subjects":{"type":"array","items":{"type":"string","format":"uuid"}}},"additionalProperties":false},"authoring":{"type":"boolean"},"actor_facts":{"type":"object","additionalProperties":false},"capture_position":{"type":"string","minLength":1}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"slice14.identity_projection","bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false}},"producer":{},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"identity"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('identity','second_factor_changed.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{user}','{"type":"object","required":["refs","actor_facts","capture_position","authoring"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"minItems":1,"maxItems":1},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"minItems":1,"maxItems":1}},"additionalProperties":false},"authoring":{"type":"boolean","const":false},"actor_facts":{"type":"object","additionalProperties":false},"capture_position":{"type":"string","format":"date-time"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":true},"source":"wp-id1.second_factor","bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":true}},"producer":{},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"identity"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post','gallery_image_added.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","required":["authoring","subject_id","occurred_at","attribution","refs"],"properties":{"authoring":{"type":"boolean"},"occurred_at":{"type":"string","format":"date-time"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["actor_type"],"properties":{"actor_type":{"type":"string"},"display_name":{"type":"string"},"alkemio":{"type":"boolean"}},"additionalProperties":false}},"reporting":{"type":"object","required":["chain"],"properties":{"chain":{"type":["array","null"],"items":{"type":"object","required":["id","entity_type"],"properties":{"id":{"type":"string","format":"uuid"},"entity_type":{"type":"string"},"handle":{"type":"string"},"name":{"type":"string"},"post_kind":{"type":"string"},"state":{"type":"string"},"document_type":{"type":"string"},"room_kind":{"type":"string"},"poll_question":{"type":"string"},"form_title":{"type":"string"}},"additionalProperties":false}},"documents":{"type":"array","items":{"type":"object","required":["id","document_type"],"properties":{"id":{"type":"string","format":"uuid"},"document_type":{"type":"string"},"handle":{"type":"string"}},"additionalProperties":false}},"links":{"type":"array","items":{"type":"object","required":["id"],"properties":{"id":{"type":"string","format":"uuid"},"title":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false},"subject_id":{"type":"string","format":"uuid"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"file.gallery_attach","bindings":{"reporting":{"owner":"core","handler":"reporting","class":"fact","template_scope":"product","replay":false,"deliver_new":true}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"post"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('space','content_edited.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{space}','{"type":"object","required":["authoring","subject_id","occurred_at","attribution","refs"],"properties":{"authoring":{"type":"boolean"},"occurred_at":{"type":"string","format":"date-time"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["actor_type"],"properties":{"actor_type":{"type":"string"},"display_name":{"type":"string"},"alkemio":{"type":"boolean"}},"additionalProperties":false}},"reporting":{"type":"object","required":["chain"],"properties":{"chain":{"type":["array","null"],"items":{"type":"object","required":["id","entity_type"],"properties":{"id":{"type":"string","format":"uuid"},"entity_type":{"type":"string"},"handle":{"type":"string"},"name":{"type":"string"},"post_kind":{"type":"string"},"state":{"type":"string"},"document_type":{"type":"string"},"room_kind":{"type":"string"},"poll_question":{"type":"string"},"form_title":{"type":"string"}},"additionalProperties":false}},"documents":{"type":"array","items":{"type":"object","required":["id","document_type"],"properties":{"id":{"type":"string","format":"uuid"},"document_type":{"type":"string"},"handle":{"type":"string"}},"additionalProperties":false}},"links":{"type":"array","items":{"type":"object","required":["id"],"properties":{"id":{"type":"string","format":"uuid"},"title":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false},"subject_id":{"type":"string","format":"uuid"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"space.update","bindings":{"reporting":{"owner":"core","handler":"reporting","class":"fact","template_scope":"product","replay":false,"deliver_new":true}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"spaces"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('template','defaults_cleared.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{platform,space}','{"type":"object","required":["template_id","cleared_slots","cleared_stage_ids","refs","attribution","authoring"],"properties":{"template_id":{"type":"string","format":"uuid"},"cleared_slots":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"cleared_stage_ids":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"authoring":{"type":"boolean"}},"anyOf":[{"properties":{"cleared_slots":{"minItems":1}}},{"properties":{"cleared_stage_ids":{"minItems":1}}}],"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"w5.template_retirement","bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false}},"producer":{},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"template"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('identity','reactivate.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["actor_id","provider","external_id","intent_audit_id","refs","authoring"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"maxItems":1,"minItems":1,"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"actor_id":{"type":"string","format":"uuid"},"provider":{"type":"string","minLength":1},"authoring":{"type":"boolean"},"external_id":{"type":"string","minLength":1},"intent_audit_id":{"type":"string","format":"uuid"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"command","owner":"core","replay":{"enabled":false},"source":"actor.lifecycle_intent","bindings":{"identity":{"owner":"core","handler":"identity.lifecycle","class":"command","template_scope":"product","replay":false}},"producer":{},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":null},"destination":"identity"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('identity.capture','bootstrapped_at','setting',DEFAULT,DEFAULT,DEFAULT,'{platform}','{"type":"string","format":"date-time"}','value',DEFAULT,'{"clone":false,"internal":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('member','joined.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{space,organization,platform}','{"type":"object","allOf":[{"if":{"properties":{"origin":{"const":"invitation"}}},"then":{"required":["request_id"]}},{"if":{"required":["authoring","resource_type"],"properties":{"authoring":{"const":false},"resource_type":{"const":"space"}}},"else":{"not":{"anyOf":[{"required":["scope_id"]},{"required":["root_space_id"]}]}},"then":{"required":["scope_id","root_space_id"]}}],"required":["actor_facts","attribution","authoring","occurred_at","origin","refs","resource_id","resource_type","roles"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"roles":{"type":"array","items":{"type":"string","minLength":1},"minItems":1,"uniqueItems":true},"origin":{"enum":["direct","invitation"]},"scope_id":{"type":"string","format":"uuid"},"authoring":{"type":"boolean"},"request_id":{"type":"string","format":"uuid"},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["display_name","handle","actor_type"],"properties":{"handle":{"type":["string","null"]},"actor_type":{"type":"string","minLength":1},"display_name":{"type":"string"},"alkemio":{"type":"boolean"}},"additionalProperties":false}},"attribution":{"type":"object","required":["effective","member"],"properties":{"member":{"type":"string","format":"uuid"},"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"},"resource_id":{"type":"string","format":"uuid"},"resource_type":{"type":"string","minLength":1},"root_space_id":{"type":"string","format":"uuid"},"reporting":{"type":"object","required":["chain"],"properties":{"chain":{"type":["array","null"],"items":{"type":"object","required":["id","entity_type"],"properties":{"id":{"type":"string","format":"uuid"},"entity_type":{"type":"string"},"handle":{"type":"string"},"name":{"type":"string"},"post_kind":{"type":"string"},"state":{"type":"string"},"document_type":{"type":"string"},"room_kind":{"type":"string"},"poll_question":{"type":"string"},"form_title":{"type":"string"}},"additionalProperties":false}},"documents":{"type":"array","items":{"type":"object","required":["id","document_type"],"properties":{"id":{"type":"string","format":"uuid"},"document_type":{"type":"string"},"handle":{"type":"string"}},"additionalProperties":false}},"links":{"type":"array","items":{"type":"object","required":["id"],"properties":{"id":{"type":"string","format":"uuid"},"title":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"slice06.membership_intent","activity":{"fields":{"root":["root_space_id"],"actor":["attribution","effective"],"scope":["scope_id"],"subject":["attribution","member"],"initiator":["attribution","initiator"],"occurred_at":["occurred_at"]},"subject":{"source":"joined actor from attribution.member, not the community or triggering actor","entity_types":["user","organization","virtual_contributor"]},"contract":"event_time_v1","selection":{"roles":["member"],"authoring":false,"resource_type":"space"},"binding_ref":"platform.activity_materialization","legacy_kind":"member-joined","legacy_emitter":"server@166037e4:services/adapters/activity-adapter/activity.adapter.ts:365-406","emitting_intent":"joinSpace, respondToRequest or setRoles; actual space MEMBER admission in the membership transaction","legacy_resource":{"kind":"contributor","evidence":"server@166037e4:services/adapters/activity-adapter/activity.adapter.ts:375","crosswalk":"actor"}},"bindings":{"activity":{"owner":"core","handler":"activity.materialize","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":"all-retained","expired_outcome":"activation_age_exceeded"}}},"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"}}},"reporting":{"owner":"core","handler":"reporting","class":"fact","template_scope":"product","replay":false,"deliver_new":true}},"producer":{"fact_fields":{"scope_id":{"when":{"authoring":false,"resource_type":"space"},"source":"subject_id"},"authoring":{"source":"authoring"},"resource_type":{"source":"resource_type"},"root_space_id":{"when":{"authoring":false,"resource_type":"space"},"source":"root_space_id"}},"attribution_equals_actors":true},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"membership","pending_capabilities":[]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('membership','requested.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{space,organization,platform}','{"type":"object","allOf":[{"if":{"properties":{"direction":{"const":"inbound"}}},"else":{"properties":{"attribution":{"not":{"required":["requester"]}}}},"then":{"properties":{"attribution":{"not":{"required":["invitee"]},"required":["requester"]}}}}],"required":["resource_id","occurred_at","roles","attribution","refs","actor_facts","request_id","direction","language","authoring"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"roles":{"type":"array","items":{"type":"string","minLength":1},"minItems":1,"uniqueItems":true},"language":{"type":["string","null"]},"authoring":{"type":"boolean"},"direction":{"enum":["inbound","outbound"]},"request_id":{"type":"string","format":"uuid"},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["display_name","handle","actor_type"],"properties":{"handle":{"type":["string","null"]},"actor_type":{"type":"string","minLength":1},"display_name":{"type":"string"}},"additionalProperties":false}},"attribution":{"type":"object","required":["effective"],"properties":{"invitee":{"type":"string","format":"uuid"},"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"},"requester":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"},"resource_id":{"type":"string","format":"uuid"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"slice06.membership_intent","bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false}},"producer":{"attribution_equals_actors":true},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"membership"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('native','call_member','message',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object"}','value',DEFAULT,'{"clone":false,"storage":true,"channel":"timeline","wire_type":"org.matrix.msc3401.call.member","action":"CREATE_MESSAGE","private":false}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('native','call_notify','message',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","required":["type","content"],"properties":{"type":{"type":"string"},"content":{"type":"object"}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"storage":true,"channel":"timeline","action":"CREATE_MESSAGE","private":false,"retry":"client"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('native','delayed_call_leave','actor_state',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["room","state_key","device","delay_ms","expires_at_unix"],"properties":{"room":{"type":"string","format":"uuid"},"state_key":{"type":"string"},"device":{"type":"string"},"delay_ms":{"type":"integer","minimum":0},"expires_at_unix":{"type":"integer","minimum":1}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"internal":true,"self_keyed":true,"keyed":true}',DEFAULT,DEFAULT,'t',DEFAULT,DEFAULT),
 ('native','breadcrumbs','actor_state',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["recent_rooms"],"properties":{"recent_rooms":{"type":"array","items":{"type":"string"}}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"internal":true,"self_keyed":true,"channel":"account_data","wire_type":"im.vector.setting.breadcrumbs"}',DEFAULT,DEFAULT,'t',DEFAULT,DEFAULT),
 ('native','chat_presence','actor_state',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["show_online"],"properties":{"show_online":{"type":"boolean"}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"internal":true,"self_keyed":true,"channel":"account_data","wire_type":"io.alkemio.chat.presence"}',DEFAULT,DEFAULT,'t',DEFAULT,DEFAULT),
 ('native','chat_folders','actor_state',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["version","folders"],"properties":{"version":{"type":"integer","const":1},"folders":{"type":"array","items":{"type":"object","required":["id","kind","position","is_hidden","shows_unread_count"],"properties":{"id":{"type":"string","pattern":"^[A-Za-z0-9_-]+$"},"kind":{"enum":["all","unread","people","groups","custom"]},"title":{"type":["string","null"]},"icon":{"type":["string","null"]},"position":{"type":"integer"},"is_hidden":{"type":"boolean"},"shows_unread_count":{"type":"boolean"},"rules":{"type":"object","properties":{"include_people":{"type":"boolean"},"include_groups":{"type":"boolean"},"unread_only":{"type":"boolean"},"exclude_muted":{"type":"boolean"}},"additionalProperties":false}},"if":{"properties":{"kind":{"const":"custom"}},"required":["kind"]},"then":{"required":["title"],"properties":{"title":{"type":"string"}}},"additionalProperties":false}},"deleted_ids":{"type":"array","items":{"type":"string","pattern":"^[A-Za-z0-9_-]+$"}}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"internal":true,"self_keyed":true,"channel":"account_data","wire_type":"io.alkemio.chat_folders"}',DEFAULT,DEFAULT,'t',DEFAULT,DEFAULT),
 ('native','device_notifications','actor_state',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["is_silenced"],"properties":{"is_silenced":{"type":"boolean"}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"internal":true,"self_keyed":true,"channel":"account_data","wire_type":"org.matrix.msc3890.local_notification_settings.","keyed":true,"state_key":"core.matrix_device"}',DEFAULT,DEFAULT,'t',DEFAULT,DEFAULT),
 ('native','contact','message',DEFAULT,DEFAULT,DEFAULT,'{user,organization}','{"type":"object","required":["body","refs"],"properties":{"body":{"type":"string"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"storage":true,"channel":"notification","state":"none","private":false}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('native','fully_read','message',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","required":["refs"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"retry":"monotone","state":"wire_type","action":"READ","channel":"account_data","private":true,"storage":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('native','marked_unread','actor_state',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["unread"],"properties":{"unread":{"type":"boolean"}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"internal":true,"self_keyed":true,"keyed":true}',DEFAULT,DEFAULT,'t',DEFAULT,DEFAULT),
 ('native','matrix_public_keys','actor_state',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["user_id","device_id","algorithms","keys","signatures"],"properties":{"user_id":{"type":"string"},"device_id":{"type":"string"},"algorithms":{"type":"array","items":{"type":"string"}},"keys":{"type":"object","additionalProperties":{"type":"string"}},"signatures":{"type":"object","additionalProperties":{"type":"object","additionalProperties":{"type":"string"}}}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"internal":true,"self_keyed":true,"keyed":true}',DEFAULT,DEFAULT,'t',DEFAULT,DEFAULT),
 ('native','media','message',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","required":["body","file_id","locator_id","media_type","refs"],"properties":{"body":{"type":"string"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"extra":{"type":"object"},"format":{"enum":["plain","html"]},"file_id":{"type":"string","format":"uuid"},"filename":{"type":"string"},"mentions":{"type":"object","properties":{"room":{"type":"boolean"},"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"locator_id":{"type":"string","format":"uuid"},"media_type":{"enum":["image","file","audio","video"]},"formatted_body":{"type":"string"},"is_falling_back":{"type":"boolean"}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"retry":"client","state":"none","action":"CREATE_MESSAGE","channel":"timeline","private":false,"storage":true,"incoming_content":true,"optional_relation":"reply"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('native','member','message',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","required":["membership","refs"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"membership":{"enum":["join","leave","ban"]}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"retry":"client","state":"none","action":"READ","channel":"timeline","private":false,"storage":true,"wire_type":"m.room.member"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('native','presence_status','actor_state',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["status_msg"],"properties":{"status_msg":{"type":"string"}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"internal":true,"self_keyed":true}',DEFAULT,DEFAULT,'t',DEFAULT,DEFAULT),
 ('native','private_receipt','message',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","required":["category","refs"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"category":{"type":"string"}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"retry":"monotone","state":"receipt","action":"READ","channel":"receipt","private":true,"storage":true,"relation":"receipt"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('native','reaction','message',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","required":["key","refs"],"properties":{"key":{"type":"string"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"extra":{"type":"object"}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"retry":"client","state":"none","action":"CREATE_MESSAGE_REACTION","channel":"timeline","private":false,"storage":true,"incoming_content":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('native','receipt','message',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","required":["category","refs"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"category":{"type":"string"}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"retry":"monotone","state":"receipt","action":"READ","channel":"receipt","private":false,"storage":true,"relation":"receipt"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('native','recent_emoji','actor_state',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["recent_emoji"],"properties":{"recent_emoji":{"type":"array","items":{"type":"object","required":["emoji","total"],"properties":{"emoji":{"type":"string"},"total":{"type":"integer","minimum":0}},"additionalProperties":false}}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"internal":true,"self_keyed":true,"channel":"account_data","wire_type":"m.recent_emoji","wire_aliases":["io.element.recent_emoji"]}',DEFAULT,DEFAULT,'t',DEFAULT,DEFAULT),
 ('native','redaction','message',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","required":["refs"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"reason":{"type":"string"}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"retry":"client","state":"none","action":"DELETE_MESSAGE","channel":"timeline","private":false,"storage":true,"owner_action":"READ","platform_moderation":{"privilege":"PLATFORM_FORUM_MANAGE","entity_type":"forum"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('native','replace','message',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","required":["body","refs"],"properties":{"body":{"type":"string"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"extra":{"type":"object"},"format":{"enum":["plain","html"]},"mentions":{"type":"object","properties":{"room":{"type":"boolean"},"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"text_type":{"enum":["emote","notice"]},"new_mentions":{"type":"object","properties":{"room":{"type":"boolean"},"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"formatted_body":{"type":"string"}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"retry":"client","state":"none","active":true,"channel":"timeline","private":false,"storage":true,"owner_action":"CONTRIBUTE","incoming_content":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('native','text','message',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","required":["body","refs"],"properties":{"body":{"type":"string"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"extra":{"type":"object"},"format":{"enum":["plain","html"]},"mentions":{"type":"object","properties":{"room":{"type":"boolean"},"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"text_type":{"enum":["emote","notice"]},"formatted_body":{"type":"string"},"is_falling_back":{"type":"boolean"}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"retry":"client","state":"none","action":"CREATE_MESSAGE","channel":"timeline","private":false,"storage":true,"incoming_content":true,"optional_relation":"reply"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('native','room_tags','actor_state',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["tags"],"properties":{"tags":{"type":"object","additionalProperties":{"type":"object","properties":{"order":{"type":"number"},"actions":{"type":"array"}},"additionalProperties":false}}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"internal":true,"self_keyed":true,"keyed":true}',DEFAULT,DEFAULT,'t',DEFAULT,DEFAULT),
 ('native','push_rules','actor_state',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","properties":{"content":{"type":"array","items":{"type":"object"}},"enabled":{"type":"object","additionalProperties":{"type":"boolean"}},"actions":{"type":"object","additionalProperties":{"type":"array"}}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"internal":true,"self_keyed":true,"keyed":true}',DEFAULT,DEFAULT,'t',DEFAULT,DEFAULT),
 ('native','sync_delivery','actor_state',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["protocol","device","client_conn_id","rooms"],"properties":{"protocol":{"type":"string","enum":["classic","sliding"]},"device":{"type":"string"},"client_conn_id":{"type":"string"},"rooms":{"type":"array","items":{"type":"object","required":["id","keys"],"properties":{"id":{"type":"string","format":"uuid"},"keys":{"type":"array","items":{"type":"object","required":["type","state_key","hash"],"properties":{"type":{"type":"string"},"state_key":{"type":"string"},"hash":{"type":"string"}},"additionalProperties":false}},"timeline_depth":{"type":"integer","minimum":0}},"additionalProperties":false}},"previous_rooms":{"$ref":"#/properties/rooms"},"expires_at_unix":{"type":"integer","minimum":1},"presence":{"type":"string","enum":["online","unavailable"]}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"internal":true,"self_keyed":true,"keyed":true}',DEFAULT,DEFAULT,'t',DEFAULT,DEFAULT),
 ('native','web_settings','actor_state',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object"}','value',DEFAULT,'{"clone":false,"internal":true,"self_keyed":true,"channel":"account_data","wire_type":"im.vector.web.settings"}',DEFAULT,DEFAULT,'t',DEFAULT,DEFAULT),
 ('oidc.client','alkemio-web-go','setting',DEFAULT,DEFAULT,DEFAULT,'{platform}','{"type":"object","allOf":[{"if":{"properties":{"admission":{"const":"broker"}}},"then":{"required":["application_type"]}},{"if":{"properties":{"client":{"properties":{"scope":{"const":"*"}}}}},"then":{"properties":{"claims":{"maxItems":0},"client":{"required":["audience"],"properties":{"audience":{"const":["urn:alkemio:matrix"]}}},"consent_ref":{"const":"matrix-device"}}}}],"required":["internal","clone","policy_ref","admission","client","consent_ref","claims"],"properties":{"clone":{"const":false},"claims":{"type":"array","items":{"enum":["alkemio_actor_id","email","email_verified","given_name","family_name"]},"uniqueItems":true},"client":{"type":"object","required":["client_name","grant_types","response_types","redirect_uris","scope","token_endpoint_auth_method","authorization_code_grant_access_token_lifespan"],"properties":{"scope":{"type":"string","minLength":1},"tos_uri":{"type":"string","minLength":1},"audience":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"logo_uri":{"type":"string","minLength":1},"client_uri":{"type":"string","minLength":1},"policy_uri":{"type":"string","minLength":1},"client_name":{"type":"string","minLength":1},"grant_types":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"client_secret":{"type":"string","pattern":"^\\{\\{[a-z_]+\\}\\}$"},"redirect_uris":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"response_types":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"post_logout_redirect_uris":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"token_endpoint_auth_method":{"enum":["none","client_secret_basic"]},"refresh_token_grant_id_token_lifespan":{"type":"string","minLength":1},"refresh_token_grant_access_token_lifespan":{"type":"string","minLength":1},"authorization_code_grant_id_token_lifespan":{"type":"string","minLength":1},"refresh_token_grant_refresh_token_lifespan":{"type":"string","minLength":1},"authorization_code_grant_access_token_lifespan":{"type":"string","minLength":1},"authorization_code_grant_refresh_token_lifespan":{"type":"string","minLength":1}},"additionalProperties":false},"internal":{"const":true},"admission":{"enum":["provisioned","broker"]},"policy_ref":{"type":"string","minLength":1},"consent_ref":{"type":"string","minLength":1},"application_type":{"enum":["native","web"]}},"additionalProperties":false}','options',DEFAULT,'{"clone":false,"claims":["alkemio_actor_id","email","email_verified"],"client":{"scope":"openid profile email offline_access alkemio","audience":["alkemio-web"],"client_name":"Alkemio Web (Go BFF)","grant_types":["authorization_code","refresh_token"],"redirect_uris":["{{public_origin}}/api/auth/oidc/callback"],"response_types":["code"],"post_logout_redirect_uris":["{{public_origin}}/logout"],"token_endpoint_auth_method":"none","refresh_token_grant_id_token_lifespan":"10m","refresh_token_grant_access_token_lifespan":"10m","authorization_code_grant_id_token_lifespan":"10m","refresh_token_grant_refresh_token_lifespan":"336h","authorization_code_grant_access_token_lifespan":"10m","authorization_code_grant_refresh_token_lifespan":"336h"},"internal":true,"admission":"provisioned","policy_ref":"alkemio-web-go@1","consent_ref":"alkemio-web-go"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('oidc.client','element-web','setting',DEFAULT,DEFAULT,DEFAULT,'{platform}','{"type":"object","allOf":[{"if":{"properties":{"admission":{"const":"broker"}}},"then":{"required":["application_type"]}},{"if":{"properties":{"client":{"properties":{"scope":{"const":"*"}}}}},"then":{"properties":{"claims":{"maxItems":0},"client":{"required":["audience"],"properties":{"audience":{"const":["urn:alkemio:matrix"]}}},"consent_ref":{"const":"matrix-device"}}}}],"required":["internal","clone","policy_ref","admission","client","consent_ref","claims"],"properties":{"clone":{"const":false},"claims":{"type":"array","items":{"enum":["alkemio_actor_id","email","email_verified","given_name","family_name"]},"uniqueItems":true},"client":{"type":"object","required":["client_name","grant_types","response_types","redirect_uris","scope","token_endpoint_auth_method","authorization_code_grant_access_token_lifespan"],"properties":{"scope":{"type":"string","minLength":1},"tos_uri":{"type":"string","minLength":1},"audience":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"logo_uri":{"type":"string","minLength":1},"client_uri":{"type":"string","minLength":1},"policy_uri":{"type":"string","minLength":1},"client_name":{"type":"string","minLength":1},"grant_types":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"client_secret":{"type":"string","pattern":"^\\{\\{[a-z_]+\\}\\}$"},"redirect_uris":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"response_types":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"post_logout_redirect_uris":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"token_endpoint_auth_method":{"enum":["none","client_secret_basic"]},"refresh_token_grant_id_token_lifespan":{"type":"string","minLength":1},"refresh_token_grant_access_token_lifespan":{"type":"string","minLength":1},"authorization_code_grant_id_token_lifespan":{"type":"string","minLength":1},"refresh_token_grant_refresh_token_lifespan":{"type":"string","minLength":1},"authorization_code_grant_access_token_lifespan":{"type":"string","minLength":1},"authorization_code_grant_refresh_token_lifespan":{"type":"string","minLength":1}},"additionalProperties":false},"internal":{"const":true},"admission":{"enum":["provisioned","broker"]},"policy_ref":{"type":"string","minLength":1},"consent_ref":{"type":"string","minLength":1},"application_type":{"enum":["native","web"]}},"additionalProperties":false}','options',DEFAULT,'{"clone":false,"claims":[],"client":{"scope":"*","audience":["urn:alkemio:matrix"],"client_name":"Element","grant_types":["authorization_code","refresh_token"],"redirect_uris":["{{element_web_origin}}/","{{element_web_origin}}/?no_universal_links=true"],"response_types":["code"],"token_endpoint_auth_method":"none","refresh_token_grant_id_token_lifespan":"10m","refresh_token_grant_access_token_lifespan":"10m","authorization_code_grant_id_token_lifespan":"10m","refresh_token_grant_refresh_token_lifespan":"336h","authorization_code_grant_access_token_lifespan":"10m","authorization_code_grant_refresh_token_lifespan":"336h"},"internal":true,"admission":"provisioned","policy_ref":"element-web@1.12.32","consent_ref":"matrix-device"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('oidc.client','matrix-client','setting',DEFAULT,DEFAULT,DEFAULT,'{platform}','{"type":"object","allOf":[{"if":{"properties":{"admission":{"const":"broker"}}},"then":{"required":["application_type"]}},{"if":{"properties":{"client":{"properties":{"scope":{"const":"*"}}}}},"then":{"properties":{"claims":{"maxItems":0},"client":{"required":["audience"],"properties":{"audience":{"const":["urn:alkemio:matrix"]}}},"consent_ref":{"const":"matrix-device"}}}}],"required":["internal","clone","policy_ref","admission","client","consent_ref","claims"],"properties":{"clone":{"const":false},"claims":{"type":"array","items":{"enum":["alkemio_actor_id","email","email_verified","given_name","family_name"]},"uniqueItems":true},"client":{"type":"object","required":["client_name","grant_types","response_types","redirect_uris","scope","token_endpoint_auth_method","authorization_code_grant_access_token_lifespan"],"properties":{"scope":{"type":"string","minLength":1},"tos_uri":{"type":"string","minLength":1},"audience":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"logo_uri":{"type":"string","minLength":1},"client_uri":{"type":"string","minLength":1},"policy_uri":{"type":"string","minLength":1},"client_name":{"type":"string","minLength":1},"grant_types":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"client_secret":{"type":"string","pattern":"^\\{\\{[a-z_]+\\}\\}$"},"redirect_uris":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"response_types":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"post_logout_redirect_uris":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"token_endpoint_auth_method":{"enum":["none","client_secret_basic"]},"refresh_token_grant_id_token_lifespan":{"type":"string","minLength":1},"refresh_token_grant_access_token_lifespan":{"type":"string","minLength":1},"authorization_code_grant_id_token_lifespan":{"type":"string","minLength":1},"refresh_token_grant_refresh_token_lifespan":{"type":"string","minLength":1},"authorization_code_grant_access_token_lifespan":{"type":"string","minLength":1},"authorization_code_grant_refresh_token_lifespan":{"type":"string","minLength":1}},"additionalProperties":false},"internal":{"const":true},"admission":{"enum":["provisioned","broker"]},"policy_ref":{"type":"string","minLength":1},"consent_ref":{"type":"string","minLength":1},"application_type":{"enum":["native","web"]}},"additionalProperties":false}','options',DEFAULT,'{"clone":false,"claims":[],"client":{"scope":"*","audience":["urn:alkemio:matrix"],"client_name":"Matrix client","grant_types":["authorization_code","refresh_token","urn:ietf:params:oauth:grant-type:device_code"],"redirect_uris":[],"response_types":["code"],"token_endpoint_auth_method":"none","refresh_token_grant_id_token_lifespan":"10m","refresh_token_grant_access_token_lifespan":"10m","authorization_code_grant_id_token_lifespan":"10m","refresh_token_grant_refresh_token_lifespan":"336h","authorization_code_grant_access_token_lifespan":"10m","authorization_code_grant_refresh_token_lifespan":"336h"},"internal":true,"admission":"broker","policy_ref":"matrix-client@1","consent_ref":"matrix-device","application_type":"native"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('oidc.client','element-classic-android','setting',DEFAULT,DEFAULT,DEFAULT,'{platform}','{"type":"object","allOf":[{"if":{"properties":{"admission":{"const":"broker"}}},"then":{"required":["application_type"]}},{"if":{"properties":{"client":{"properties":{"scope":{"const":"*"}}}}},"then":{"properties":{"claims":{"maxItems":0},"client":{"required":["audience"],"properties":{"audience":{"const":["urn:alkemio:matrix"]}}},"consent_ref":{"const":"matrix-device"}}}}],"required":["internal","clone","policy_ref","admission","client","consent_ref","claims"],"properties":{"clone":{"const":false},"claims":{"type":"array","items":{"enum":["alkemio_actor_id","email","email_verified","given_name","family_name"]},"uniqueItems":true},"client":{"type":"object","required":["client_name","grant_types","response_types","redirect_uris","scope","token_endpoint_auth_method","authorization_code_grant_access_token_lifespan"],"properties":{"scope":{"type":"string","minLength":1},"tos_uri":{"type":"string","minLength":1},"audience":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"logo_uri":{"type":"string","minLength":1},"client_uri":{"type":"string","minLength":1},"policy_uri":{"type":"string","minLength":1},"client_name":{"type":"string","minLength":1},"grant_types":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"client_secret":{"type":"string","pattern":"^\\{\\{[a-z_]+\\}\\}$"},"redirect_uris":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"response_types":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"post_logout_redirect_uris":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"token_endpoint_auth_method":{"enum":["none","client_secret_basic"]},"refresh_token_grant_id_token_lifespan":{"type":"string","minLength":1},"refresh_token_grant_access_token_lifespan":{"type":"string","minLength":1},"authorization_code_grant_id_token_lifespan":{"type":"string","minLength":1},"refresh_token_grant_refresh_token_lifespan":{"type":"string","minLength":1},"authorization_code_grant_access_token_lifespan":{"type":"string","minLength":1},"authorization_code_grant_refresh_token_lifespan":{"type":"string","minLength":1}},"additionalProperties":false},"internal":{"const":true},"admission":{"enum":["provisioned","broker"]},"policy_ref":{"type":"string","minLength":1},"consent_ref":{"type":"string","minLength":1},"application_type":{"enum":["native","web"]}},"additionalProperties":false}','options',DEFAULT,'{"policy_ref":"element-classic-android@1.6.66","admission":"provisioned","client":{"client_name":"Element Classic Android OIDC bridge","grant_types":["authorization_code"],"response_types":["code"],"redirect_uris":["{{public_origin}}/_matrix/client/v3/login/sso/callback"],"scope":"*","audience":["urn:alkemio:matrix"],"token_endpoint_auth_method":"none","authorization_code_grant_access_token_lifespan":"48h"},"consent_ref":"matrix-device","claims":[],"internal":true,"clone":false}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('oidc.client','alkemio-messenger','setting',DEFAULT,DEFAULT,DEFAULT,'{platform}','{"type":"object","allOf":[{"if":{"properties":{"admission":{"const":"broker"}}},"then":{"required":["application_type"]}},{"if":{"properties":{"client":{"properties":{"scope":{"const":"*"}}}}},"then":{"properties":{"consent_ref":{"const":"matrix-device"}}}}],"required":["internal","clone","policy_ref","admission","client","consent_ref","claims"],"properties":{"clone":{"const":false},"claims":{"type":"array","items":{"enum":["alkemio_actor_id","email","email_verified","given_name","family_name"]},"uniqueItems":true},"client":{"type":"object","required":["client_name","grant_types","response_types","redirect_uris","scope","token_endpoint_auth_method","authorization_code_grant_access_token_lifespan"],"properties":{"scope":{"type":"string","minLength":1},"tos_uri":{"type":"string","minLength":1},"audience":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"logo_uri":{"type":"string","minLength":1},"client_uri":{"type":"string","minLength":1},"policy_uri":{"type":"string","minLength":1},"client_name":{"type":"string","minLength":1},"grant_types":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"client_secret":{"type":"string","pattern":"^\\{\\{[a-z_]+\\}\\}$"},"redirect_uris":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"response_types":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"post_logout_redirect_uris":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"token_endpoint_auth_method":{"enum":["none","client_secret_basic"]},"refresh_token_grant_id_token_lifespan":{"type":"string","minLength":1},"refresh_token_grant_access_token_lifespan":{"type":"string","minLength":1},"authorization_code_grant_id_token_lifespan":{"type":"string","minLength":1},"refresh_token_grant_refresh_token_lifespan":{"type":"string","minLength":1},"authorization_code_grant_access_token_lifespan":{"type":"string","minLength":1},"authorization_code_grant_refresh_token_lifespan":{"type":"string","minLength":1}},"additionalProperties":false},"internal":{"const":true},"admission":{"enum":["provisioned","broker"]},"policy_ref":{"type":"string","minLength":1},"consent_ref":{"type":"string","minLength":1},"application_type":{"enum":["native","web"]},"consent_page":{"const":true}},"additionalProperties":false}','options',DEFAULT,'{"clone":false,"claims":["alkemio_actor_id","email","email_verified"],"client":{"scope":"*","audience":["urn:alkemio:matrix","alkemio-web"],"client_name":"Alkemio Messenger","grant_types":["authorization_code","refresh_token"],"redirect_uris":["io.alkem.messenger:/callback","http://127.0.0.1/callback"],"response_types":["code"],"token_endpoint_auth_method":"none","refresh_token_grant_id_token_lifespan":"10m","refresh_token_grant_access_token_lifespan":"10m","authorization_code_grant_id_token_lifespan":"10m","refresh_token_grant_refresh_token_lifespan":"336h","authorization_code_grant_access_token_lifespan":"10m","authorization_code_grant_refresh_token_lifespan":"336h","client_uri":"https://alkem.io"},"internal":true,"admission":"provisioned","policy_ref":"alkemio-messenger@1","consent_ref":"matrix-device","consent_page":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('oidc.consent','alkemio-web-go','setting',DEFAULT,DEFAULT,DEFAULT,'{platform}','{"type":"object","allOf":[{"if":{"required":["device_prefix"]},"then":{"required":["device_pattern","device_refused","extra"]}}],"required":["internal","clone","scopes"],"properties":{"clone":{"const":false},"extra":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"scopes":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"internal":{"const":true},"act_as_prefix":{"type":"string","minLength":1},"device_prefix":{"type":"string","minLength":1},"device_pattern":{"type":"string","minLength":1},"device_refused":{"type":"string","minLength":1}},"additionalProperties":false}','options',DEFAULT,'{"clone":false,"scopes":["openid","profile","email","offline_access","alkemio"],"internal":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('oidc.consent','matrix-device','setting',DEFAULT,DEFAULT,DEFAULT,'{platform}','{"type":"object","allOf":[{"if":{"required":["device_prefix"]},"then":{"required":["device_pattern","device_refused","extra"]}}],"required":["internal","clone","scopes"],"properties":{"clone":{"const":false},"extra":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"scopes":{"type":"array","items":{"type":"string","minLength":1},"uniqueItems":true},"internal":{"const":true},"act_as_prefix":{"type":"string","minLength":1},"device_prefix":{"type":"string","minLength":1},"device_pattern":{"type":"string","minLength":1},"device_refused":{"type":"string","minLength":1}},"additionalProperties":false}','options',DEFAULT,'{"clone":false,"extra":["offline_access"],"scopes":["urn:matrix:client:api:*"],"internal":true,"act_as_prefix":"urn:alkemio:act-as:","device_prefix":"urn:matrix:client:device:","device_pattern":"^[\\x21\\x23-\\x5B\\x5D-\\x7E]+$","device_refused":"|"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('parking','organization.retained','setting',DEFAULT,DEFAULT,DEFAULT,'{parked_actor}','{"type":"object","required":["legal_name","domain","website","contact_email","verification_requested_at","verified_at","handle","verification_state","status"],"properties":{"domain":{"type":["string","null"]},"handle":{"type":["string","null"]},"status":{"type":"string"},"website":{"type":["string","null"]},"legal_name":{"type":["string","null"]},"verified_at":{"type":["string","null"]},"contact_email":{"type":["string","null"]},"verification_state":{"type":"string"},"verification_requested_at":{"type":["string","null"]}},"additionalProperties":false}','value',DEFAULT,'{"storage":true,"privileges":{"write":"internal"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('parking','guest.retained','setting',DEFAULT,DEFAULT,DEFAULT,'{parked_actor}','{"type":"object","required":["session_ref","display_name","expires_at","handle"],"properties":{"session_ref":{"type":"string"},"display_name":{"type":"string"},"expires_at":{"type":"string"},"handle":{"type":["string","null"]}},"additionalProperties":false}','value',DEFAULT,'{"storage":true,"privileges":{"write":"internal"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('parking','user.retained','setting',DEFAULT,DEFAULT,DEFAULT,'{parked_actor}','{"type":"object","required":["first_name","last_name","phone","last_seen_at","password_credential_updated_at","handle","email","email_verified","terms","status"],"properties":{"email":{"type":"string"},"phone":{"type":["string","null"]},"terms":{"type":"boolean"},"handle":{"type":["string","null"]},"status":{"type":"string"},"last_name":{"type":["string","null"]},"first_name":{"type":["string","null"]},"last_seen_at":{"type":["string","null"]},"email_verified":{"type":"boolean"},"password_credential_updated_at":{"type":["string","null"]}},"additionalProperties":false}','value',DEFAULT,'{"storage":true,"privileges":{"write":"internal"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('parking','account.retained','setting',DEFAULT,DEFAULT,DEFAULT,'{parked_actor}','{"type":"object","required":["handle"],"properties":{"handle":{"type":["string","null"]}},"additionalProperties":false}','value',DEFAULT,'{"storage":true,"privileges":{"write":"internal"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('parking','virtual_contributor.retained','setting',DEFAULT,DEFAULT,DEFAULT,'{parked_actor}','{"type":"object","required":["handle","kind","ai_persona_id","knowledge_kind","knowledge_entity_id","listed","discovery_scope","status"],"properties":{"handle":{"type":["string","null"]},"kind":{"type":"string"},"ai_persona_id":{"type":["string","null"]},"knowledge_kind":{"type":["string","null"]},"knowledge_entity_id":{"type":["string","null"]},"listed":{"type":"boolean"},"discovery_scope":{"type":"string"},"status":{"type":"string"}},"additionalProperties":false}','value',DEFAULT,'{"storage":true,"privileges":{"write":"internal"}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post','changed.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","required":["post_id","refs","authoring"],"properties":{"refs":{"type":"object","required":["subjects"],"properties":{"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"post_id":{"type":"string","format":"uuid"},"authoring":{"type":"boolean"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"reconcile","owner":"core","replay":{"enabled":false},"source":"slice05a.post_intent","bindings":{},"producer":{},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"post","pending_capabilities":["matrix"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post','published.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","allOf":[{"if":{"required":["authoring"],"properties":{"authoring":{"const":false}}},"else":{"not":{"anyOf":[{"required":["parent_set_kind"]},{"required":["parent_visibility"]},{"required":["parent_type"]}]}},"then":{"required":["parent_set_kind","parent_visibility","parent_type"]}},{"if":{"required":["parent_set_kind"],"properties":{"parent_set_kind":{"const":"space"}}},"then":{"required":["scope_id","root_space_id"]},"else":{"not":{"anyOf":[{"required":["scope_id"]},{"required":["root_space_id"]}]}}}],"required":["authoring","kind","notify","occurred_at","parent_id","post_id","refs"],"properties":{"kind":{"type":"string","minLength":1},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"notify":{"type":"boolean"},"post_id":{"type":"string","format":"uuid"},"scope_id":{"type":"string","format":"uuid"},"authoring":{"type":"boolean"},"parent_id":{"type":"string","format":"uuid"},"occurred_at":{"type":"string","format":"date-time"},"parent_type":{"type":"string","minLength":1},"root_space_id":{"type":"string","format":"uuid"},"parent_set_kind":{"type":"string","minLength":1},"parent_visibility":{"type":"string","minLength":1},"reporting":{"type":"object","required":["chain"],"properties":{"chain":{"type":["array","null"],"items":{"type":"object","required":["id","entity_type"],"properties":{"id":{"type":"string","format":"uuid"},"entity_type":{"type":"string"},"handle":{"type":"string"},"name":{"type":"string"},"post_kind":{"type":"string"},"state":{"type":"string"},"document_type":{"type":"string"},"room_kind":{"type":"string"},"poll_question":{"type":"string"},"form_title":{"type":"string"}},"additionalProperties":false}},"documents":{"type":"array","items":{"type":"object","required":["id","document_type"],"properties":{"id":{"type":"string","format":"uuid"},"document_type":{"type":"string"},"handle":{"type":"string"}},"additionalProperties":false}},"links":{"type":"array","items":{"type":"object","required":["id"],"properties":{"id":{"type":"string","format":"uuid"},"title":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["actor_type"],"properties":{"actor_type":{"type":"string"},"display_name":{"type":"string"},"alkemio":{"type":"boolean"}},"additionalProperties":false}}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"slice05a.post_intent","activity":{"fields":{"root":["root_space_id"],"actor":["refs","actors","0"],"scope":["scope_id"],"subject":["post_id"],"occurred_at":["occurred_at"]},"subject":{"source":"published callout post","entity_types":["post"]},"contract":"event_time_v1","selection":{"authoring":false,"parent_type":"space","parent_set_kind":"space","parent_visibility":"published"},"binding_ref":"platform.activity_materialization","legacy_kind":"callout-published","legacy_emitter":"server@166037e4:domain/collaboration/callouts-set/callouts.set.resolver.mutations.ts:350-373; domain/collaboration/callout/callout.resolver.mutations.ts:465-479","emitting_intent":"createPost(publish=true), publish or restore; top-level callout publication only","legacy_resource":{"kind":"callout","evidence":"server@166037e4:services/adapters/activity-adapter/activity.adapter.ts:114","crosswalk":"post"}},"bindings":{"activity":{"owner":"core","handler":"activity.materialize","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":"all-retained","expired_outcome":"activation_age_exceeded"}}},"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"}}},"reporting":{"owner":"core","handler":"reporting","class":"fact","template_scope":"product","replay":false,"deliver_new":true},"search":{"owner":"core","handler":"search","class":"reconcile","template_scope":"product","replay":false,"deliver_new":true}},"producer":{"fact_fields":{"scope_id":{"when":{"authoring":false,"parent_set_kind":"space"},"source":"scope_id"},"authoring":{"source":"authoring"},"parent_type":{"when":{"authoring":false},"source":"parent_type"},"root_space_id":{"when":{"authoring":false,"parent_set_kind":"space"},"source":"root_space_id"},"parent_visibility":{"when":{"authoring":false},"source":"post_status"},"parent_set_kind":{"when":{"authoring":false},"source":"parent_set_kind"}}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"post","pending_capabilities":["matrix"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post','response.created.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","allOf":[{"if":{"required":["authoring"],"properties":{"authoring":{"const":false}}},"else":{"not":{"anyOf":[{"required":["parent_set_kind"]},{"required":["parent_visibility"]},{"required":["parent_type"]}]}},"then":{"required":["parent_set_kind","parent_visibility","parent_type"]}},{"if":{"required":["parent_set_kind"],"properties":{"parent_set_kind":{"const":"space"}}},"then":{"required":["scope_id","root_space_id"]},"else":{"not":{"anyOf":[{"required":["scope_id"]},{"required":["root_space_id"]}]}}},{"if":{"required":["response_visibility"]},"then":{"properties":{"kind":{"const":"form_response"}}}}],"required":["authoring","kind","notify","occurred_at","parent_id","post_id","refs"],"properties":{"kind":{"type":"string","minLength":1},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"notify":{"type":"boolean"},"post_id":{"type":"string","format":"uuid"},"scope_id":{"type":"string","format":"uuid"},"authoring":{"type":"boolean"},"parent_id":{"type":"string","format":"uuid"},"occurred_at":{"type":"string","format":"date-time"},"parent_type":{"type":"string","minLength":1},"root_space_id":{"type":"string","format":"uuid"},"parent_set_kind":{"type":"string","minLength":1},"parent_visibility":{"type":"string","minLength":1},"reporting":{"type":"object","required":["chain"],"properties":{"chain":{"type":["array","null"],"items":{"type":"object","required":["id","entity_type"],"properties":{"id":{"type":"string","format":"uuid"},"entity_type":{"type":"string"},"handle":{"type":"string"},"name":{"type":"string"},"post_kind":{"type":"string"},"state":{"type":"string"},"document_type":{"type":"string"},"room_kind":{"type":"string"},"poll_question":{"type":"string"},"form_title":{"type":"string"}},"additionalProperties":false}},"documents":{"type":"array","items":{"type":"object","required":["id","document_type"],"properties":{"id":{"type":"string","format":"uuid"},"document_type":{"type":"string"},"handle":{"type":"string"}},"additionalProperties":false}},"links":{"type":"array","items":{"type":"object","required":["id"],"properties":{"id":{"type":"string","format":"uuid"},"title":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["actor_type"],"properties":{"actor_type":{"type":"string"},"display_name":{"type":"string"},"alkemio":{"type":"boolean"}},"additionalProperties":false}},"response_visibility":{"enum":["admins","members","own"]}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"slice05a.post_intent","activity":{"fields":{"root":["root_space_id"],"actor":["refs","actors","0"],"scope":["scope_id"],"subject":["post_id"],"occurred_at":["occurred_at"]},"subject":{"source":"created text or task response post","entity_types":["post"]},"contract":"event_time_v1","selection":[{"kind":"text","authoring":false,"parent_type":"post","parent_set_kind":"space","parent_visibility":"published"},{"kind":"task","authoring":false,"parent_type":"post","parent_set_kind":"space","parent_visibility":"published"}],"binding_ref":"platform.activity_materialization","legacy_kind":"post-created","legacy_emitter":"server@166037e4:domain/collaboration/callout/callout.resolver.mutations.ts:692-711,979-1005","emitting_intent":"createPost; committed text or task response creation only, not later republish","legacy_resource":{"kind":"post","evidence":"server@166037e4:services/adapters/activity-adapter/activity.adapter.ts:157","crosswalk":"post"}},"bindings":{"activity":{"owner":"core","handler":"activity.materialize","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":"all-retained","expired_outcome":"activation_age_exceeded"}}},"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false,"retention":{"source":"retain_source_until_explicit_retention_policy","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"}}},"reporting":{"owner":"core","handler":"reporting","class":"fact","template_scope":"product","replay":false,"deliver_new":true},"search":{"owner":"core","handler":"search","class":"reconcile","template_scope":"product","replay":false,"deliver_new":true}},"producer":{"fact_fields":{"scope_id":{"when":{"authoring":false,"parent_set_kind":"space"},"source":"scope_id"},"authoring":{"source":"authoring"},"parent_type":{"when":{"authoring":false},"source":"parent_type"},"root_space_id":{"when":{"authoring":false,"parent_set_kind":"space"},"source":"root_space_id"},"parent_visibility":{"when":{"authoring":false},"source":"parent_visibility"},"parent_set_kind":{"when":{"authoring":false},"source":"parent_set_kind"}}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"post","pending_capabilities":["matrix"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post_kind','contributors','setting',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","required":["types"],"properties":{"map":{"type":"object","required":["longitude","latitude","zoom"],"properties":{"zoom":{"type":"number","maximum":22,"minimum":0},"latitude":{"type":"number","maximum":90,"minimum":-90},"longitude":{"type":"number","maximum":180,"minimum":-180}},"additionalProperties":false},"view":{"enum":["list","map"],"default":"list"},"types":{"type":"array","items":{"enum":["user","organization","virtual_contributor"]},"minItems":1},"selection":{"type":"object","properties":{"mode":{"enum":["auto","custom"],"default":"auto"}},"additionalProperties":false},"default_type":{"enum":["user","organization","virtual_contributor"]}},"additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post_kind','cta','setting',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post_kind','document','setting',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post_kind','event','setting',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post_kind','form','setting',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post_kind','form_response_defaults','setting',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","required":["questions"],"properties":{"title":{"type":"string","maxLength":512},"questions":{"type":"array","items":{"type":"object","allOf":[{"if":{"properties":{"type":{"enum":["single_choice","multiple_choice"]}}},"else":{"not":{"required":["options"]}},"then":{"required":["options"]}}],"required":["id","prompt","type"],"properties":{"id":{"type":"string","format":"uuid"},"type":{"enum":["short_text","long_text","single_choice","multiple_choice"]},"prompt":{"type":"string","pattern":"\\S","maxLength":512,"minLength":1},"options":{"type":"array","items":{"type":"object","required":["id","label"],"properties":{"id":{"type":"string","format":"uuid"},"label":{"type":"string","pattern":"\\S","maxLength":512,"minLength":1}},"additionalProperties":false},"maxItems":20,"minItems":2},"required":{"type":"boolean"},"explanation":{"type":"string","maxLength":2048}},"additionalProperties":false},"maxItems":50,"minItems":1},"description":{"type":"string","maxLength":2048},"default_collapsed":{"type":"boolean"}},"additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post_kind','form_response','setting',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post_kind','gallery','setting',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post_kind','link','setting',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post_kind','poll','setting',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post_kind','spaces','setting',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","properties":{"selection":{"type":"object","properties":{"mode":{"enum":["auto","custom"],"default":"auto"}},"additionalProperties":false},"card_variant":{"enum":["compact","expanded"],"default":"compact"}},"additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post_kind','task','setting',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post_kind','text','setting',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post_kind','task_board','setting',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","additionalProperties":false}','value',DEFAULT,'{}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('push','transport.apns','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["endpoint"],"properties":{"endpoint":{"type":"string"}}}','value',DEFAULT,'{"class":"native","adapter":"apns","internal":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('push','transport.fcm','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["endpoint"],"properties":{"endpoint":{"type":"string"}}}','value',DEFAULT,'{"class":"native","adapter":"fcm","internal":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('push','transport.webpush','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["endpoint","keys"],"properties":{"keys":{"type":"object"},"endpoint":{"type":"string"}}}','value',DEFAULT,'{"class":"browser","adapter":"webpush","internal":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('push','transport.matrix','setting',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["endpoint"],"properties":{"endpoint":{"type":"string"}}}','value',DEFAULT,'{"class":"pusher","adapter":"matrix","internal":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('trust','agent_model_card','attestation',DEFAULT,DEFAULT,DEFAULT,'{virtual_contributor}','{"type":"object","properties":{"aiEngine":{"type":["object","null"],"required":["isExternal","isUsingOpenWeightsModel","canAccessWebWhenAnswering","isInteractionDataUsedForTraining","areAnswersRestrictedToBodyOfKnowledge","hostingLocation","additionalTechnicalDetails"],"properties":{"isExternal":{"type":"boolean"},"hostingLocation":{"type":"string"},"isUsingOpenWeightsModel":{"type":"boolean"},"canAccessWebWhenAnswering":{"type":"boolean"},"additionalTechnicalDetails":{"type":"string","format":"uri"},"isInteractionDataUsedForTraining":{"type":["boolean","null"]},"areAnswersRestrictedToBodyOfKnowledge":{"type":"string"}},"additionalProperties":false},"monitoring":{"type":["object","null"],"required":["isUsageMonitoredByAlkemio"],"properties":{"isUsageMonitoredByAlkemio":{"type":"boolean"}},"additionalProperties":false},"spaceUsage":{"type":["array","null"],"items":{"type":"object","required":["modelCardEntry","flags"],"properties":{"flags":{"type":"array","items":{"type":"object","required":["name","enabled"],"properties":{"name":{"enum":["space-capability-tagging","space-capability-create-content","space-capability-community-management","space-data-access-about","space-data-access-content","space-data-access-subspaces","space-role-member","space-role-admin"]},"enabled":{"type":"boolean"}},"additionalProperties":false}},"modelCardEntry":{"enum":["space-capabilities","space-data-access","space-role-required"]}},"additionalProperties":false}}},"additionalProperties":false}','value',DEFAULT,'{"formats":["jws"],"issuers":"platform","chain_on_change":true}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('trust','agent_output','attestation',DEFAULT,DEFAULT,DEFAULT,'{room}',DEFAULT,'value',DEFAULT,'{"formats":["jws"],"issuers":"platform"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('trust','content_signature','attestation',DEFAULT,DEFAULT,DEFAULT,'{document}',DEFAULT,'value',DEFAULT,'{"formats":["pades","cades"],"issuers":"holder"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('trust','org_verified','attestation',DEFAULT,DEFAULT,DEFAULT,'{organization}',DEFAULT,'value',DEFAULT,'{"formats":["jws","sd_jwt_vc"],"issuers":"platform"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('identity','registered.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{user}','{"type":"object","required":["refs","actor_facts","authoring"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"minItems":1,"maxItems":1},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"maxItems":0}},"additionalProperties":false},"actor_facts":{"type":"object","additionalProperties":false},"authoring":{"type":"boolean"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"slice14.identity_projection","bindings":{"invitation_claim":{"owner":"core","handler":"membership.invitation_claim","class":"fact","template_scope":"product","replay":false},"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false},"search":{"owner":"core","handler":"search","class":"reconcile","template_scope":"product","replay":false,"deliver_new":true}},"producer":{},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"identity","pending_capabilities":["domain_association"]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('space','created.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{space}','{"type":"object","required":["attribution","authoring","occurred_at","refs","subject_id"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"authoring":{"type":"boolean"},"subject_id":{"type":"string","format":"uuid"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"023.space_created","bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false},"search":{"owner":"core","handler":"search","class":"reconcile","template_scope":"product","replay":false,"deliver_new":true}},"producer":{"route":{"match":{"entity_type":"space","parent_type":"platform"},"intent":"createSpace","aggregate":"self"},"fact_fields":{"refs":{"source":"refs"},"authoring":{"source":"authoring"},"subject_id":{"source":"subject_id"},"attribution":{"source":"attribution"}}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"space"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('access','changed.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["scope"],"properties":{"scope":{"enum":["actor","subtree"]}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","bindings":{},"retention":{"published_max_age_seconds":604800},"producer":{"fact_fields":{}}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('document','deleted.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{document}','{"type":"object","required":["document_id","refs"],"properties":{"document_id":{"type":"string","format":"uuid"},"refs":{"type":"object","required":["subjects"],"properties":{"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"minItems":1,"maxItems":1}},"additionalProperties":false}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","bindings":{"search":{"owner":"core","handler":"search","class":"reconcile","template_scope":"product","replay":false,"deliver_new":true}},"producer":{"fact_fields":{}},"retention":{"published_max_age_seconds":604800}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('document','edited.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{document}','{"type":"object","required":["document_id","write_actors","readonly_actors","refs","authoring"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"minItems":1,"maxItems":1}},"additionalProperties":false},"authoring":{"type":"boolean"},"document_id":{"type":"string","format":"uuid"},"write_actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"readonly_actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"reporting":{"type":"object","required":["chain"],"properties":{"chain":{"type":["array","null"],"items":{"type":"object","required":["id","entity_type"],"properties":{"id":{"type":"string","format":"uuid"},"entity_type":{"type":"string"},"handle":{"type":"string"},"name":{"type":"string"},"post_kind":{"type":"string"},"state":{"type":"string"},"document_type":{"type":"string"},"room_kind":{"type":"string"},"poll_question":{"type":"string"},"form_title":{"type":"string"}},"additionalProperties":false}},"documents":{"type":"array","items":{"type":"object","required":["id","document_type"],"properties":{"id":{"type":"string","format":"uuid"},"document_type":{"type":"string"},"handle":{"type":"string"}},"additionalProperties":false}},"links":{"type":"array","items":{"type":"object","required":["id"],"properties":{"id":{"type":"string","format":"uuid"},"title":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["actor_type"],"properties":{"actor_type":{"type":"string"},"display_name":{"type":"string"},"alkemio":{"type":"boolean"}},"additionalProperties":false}}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","replay":{"enabled":false},"source":"app.DocumentWindowEvent","bindings":{"reporting":{"owner":"core","handler":"reporting","class":"fact","template_scope":"product","replay":false,"deliver_new":true}},"producer":{},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"documents","pending_capabilities":[]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('document','viewed.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{document}','{"type":"object","required":["document_id","write_actors","readonly_actors","refs","authoring"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"minItems":1,"maxItems":1}},"additionalProperties":false},"authoring":{"type":"boolean"},"document_id":{"type":"string","format":"uuid"},"write_actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"readonly_actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"reporting":{"type":"object","required":["chain"],"properties":{"chain":{"type":["array","null"],"items":{"type":"object","required":["id","entity_type"],"properties":{"id":{"type":"string","format":"uuid"},"entity_type":{"type":"string"},"handle":{"type":"string"},"name":{"type":"string"},"post_kind":{"type":"string"},"state":{"type":"string"},"document_type":{"type":"string"},"room_kind":{"type":"string"},"poll_question":{"type":"string"},"form_title":{"type":"string"}},"additionalProperties":false}},"documents":{"type":"array","items":{"type":"object","required":["id","document_type"],"properties":{"id":{"type":"string","format":"uuid"},"document_type":{"type":"string"},"handle":{"type":"string"}},"additionalProperties":false}},"links":{"type":"array","items":{"type":"object","required":["id"],"properties":{"id":{"type":"string","format":"uuid"},"title":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["actor_type"],"properties":{"actor_type":{"type":"string"},"display_name":{"type":"string"},"alkemio":{"type":"boolean"}},"additionalProperties":false}}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"file","replay":{"enabled":false},"source":"wp-fil2.wopi_contribution_window","bindings":{"reporting":{"owner":"core","handler":"reporting","class":"fact","template_scope":"product","replay":false,"deliver_new":true}},"producer":{},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"documents","pending_capabilities":[]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('document','opened.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{document}','{"type":"object","required":["document_id","actor_id","refs","authoring"],"properties":{"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"minItems":1,"maxItems":1}},"additionalProperties":false},"actor_id":{"type":"string","format":"uuid"},"authoring":{"type":"boolean"},"document_id":{"type":"string","format":"uuid"},"reporting":{"type":"object","required":["chain"],"properties":{"chain":{"type":["array","null"],"items":{"type":"object","required":["id","entity_type"],"properties":{"id":{"type":"string","format":"uuid"},"entity_type":{"type":"string"},"handle":{"type":"string"},"name":{"type":"string"},"post_kind":{"type":"string"},"state":{"type":"string"},"document_type":{"type":"string"},"room_kind":{"type":"string"},"poll_question":{"type":"string"},"form_title":{"type":"string"}},"additionalProperties":false}},"documents":{"type":"array","items":{"type":"object","required":["id","document_type"],"properties":{"id":{"type":"string","format":"uuid"},"document_type":{"type":"string"},"handle":{"type":"string"}},"additionalProperties":false}},"links":{"type":"array","items":{"type":"object","required":["id"],"properties":{"id":{"type":"string","format":"uuid"},"title":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["actor_type"],"properties":{"actor_type":{"type":"string"},"display_name":{"type":"string"},"alkemio":{"type":"boolean"}},"additionalProperties":false}}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"wp-fil2.open_document","bindings":{"reporting":{"owner":"core","handler":"reporting","class":"fact","template_scope":"product","replay":false,"deliver_new":true}},"producer":{},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":null,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"documents","pending_capabilities":[]}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('entity','changed.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{space,post,document,user,organization,template,innovation_pack}','{"type":"object","required":["entity_id","refs","authoring"],"properties":{"entity_id":{"type":"string","format":"uuid"},"refs":{"type":"object","required":["subjects"],"properties":{"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true,"minItems":1},"subtrees":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true,"minItems":1}},"additionalProperties":false},"authoring":{"type":"boolean"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"reconcile","owner":"core","replay":{"enabled":false},"source":"wp-srch1.entity_changed","bindings":{"search":{"owner":"core","handler":"search","class":"reconcile","template_scope":"construction","replay":false,"deliver_new":true}},"producer":{},"destination":"search","retention":{"published_max_age_seconds":604800}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('chat','message.changed.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","required":["room_id","message_id","operation","refs","attribution","authoring"],"properties":{"room_id":{"type":"string","format":"uuid"},"message_id":{"type":"string","format":"uuid"},"operation":{"type":"string","enum":["sent","removed"]},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"authoring":{"type":"boolean"},"reply_to_id":{"type":"string","format":"uuid"},"mentioned_actor_ids":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"reporting":{"type":"object","required":["chain"],"properties":{"chain":{"type":["array","null"],"items":{"type":"object","required":["id","entity_type"],"properties":{"id":{"type":"string","format":"uuid"},"entity_type":{"type":"string"},"handle":{"type":"string"},"name":{"type":"string"},"post_kind":{"type":"string"},"state":{"type":"string"},"document_type":{"type":"string"},"room_kind":{"type":"string"},"poll_question":{"type":"string"},"form_title":{"type":"string"}},"additionalProperties":false}},"documents":{"type":"array","items":{"type":"object","required":["id","document_type"],"properties":{"id":{"type":"string","format":"uuid"},"document_type":{"type":"string"},"handle":{"type":"string"}},"additionalProperties":false}},"links":{"type":"array","items":{"type":"object","required":["id"],"properties":{"id":{"type":"string","format":"uuid"},"title":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["actor_type"],"properties":{"actor_type":{"type":"string"},"display_name":{"type":"string"},"alkemio":{"type":"boolean"}},"additionalProperties":false}}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","replay":{"enabled":false},"bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false},"reporting":{"owner":"core","handler":"reporting","class":"fact","template_scope":"product","replay":false,"deliver_new":true},"vc-mentions":{"owner":"core","handler":"ai.invocation","class":"fact","template_scope":"product","replay":false,"deliver_new":true},"search":{"owner":"core","handler":"search","class":"fact","template_scope":"product","replay":false,"deliver_new":true}},"retention":{"published_max_age_seconds":604800}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('chat','message.text.changed.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","required":["room_id","message_id","refs","authoring"],"properties":{"room_id":{"type":"string","format":"uuid"},"message_id":{"type":"string","format":"uuid"},"edit_id":{"type":"string","format":"uuid"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"authoring":{"type":"boolean"},"mentioned_actor_ids":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","replay":{"enabled":false},"bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false},"search":{"owner":"core","handler":"search","class":"fact","template_scope":"product","replay":false,"deliver_new":true}},"retention":{"published_max_age_seconds":604800}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('chat','call.ringing.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","required":["room_id","message_id","operation","refs","authoring","video"],"properties":{"room_id":{"type":"string","format":"uuid"},"message_id":{"type":"string","format":"uuid"},"operation":{"const":"ring"},"mentioned_actor_ids":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"room_mention":{"type":"boolean"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"authoring":{"type":"boolean"},"video":{"type":"boolean"},"expires_ms":{"type":"integer"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","replay":{"enabled":false},"bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false}},"retention":{"published_max_age_seconds":604800}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('chat','receipt.advanced.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","required":["room_id","reader_id","refs","authoring"],"properties":{"room_id":{"type":"string","format":"uuid"},"reader_id":{"type":"string","format":"uuid"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"authoring":{"type":"boolean"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","replay":{"enabled":false},"bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false}},"retention":{"published_max_age_seconds":604800}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('ai','result.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{room}','{"type":"object","required":["v","invocation_id","message_id","refs","authoring"],"properties":{"v":{"type":"integer","const":1},"invocation_id":{"type":"string","format":"uuid"},"message_id":{"type":"string","format":"uuid"},"body":{"type":"string"},"external_ref":{"type":"string"},"failed":{"type":"boolean"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"authoring":{"type":"boolean"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","replay":{"enabled":false},"bindings":{"vc-replies":{"owner":"core","handler":"ai.invocation","class":"fact","template_scope":"product","replay":false}},"retention":{"published_max_age_seconds":604800}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('native','notification_inbox_version','actor_state',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["kind","scope","version"],"properties":{"kind":{"type":"string","const":"notifications"},"scope":{"type":"string","format":"uuid"},"version":{"type":"string","format":"uuid"}},"additionalProperties":false}','value',DEFAULT,'{"clone":false,"internal":true,"self_keyed":true}',DEFAULT,DEFAULT,'t',DEFAULT,DEFAULT),
 ('identity','user_profile_removed.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{platform}','{"type":"object","additionalProperties":false,"required":["removed_user_id","operator_id","refs","authoring"],"properties":{"removed_user_id":{"type":"string","format":"uuid"},"operator_id":{"type":"string","format":"uuid"},"refs":{"type":"object","required":["actors","subjects"],"additionalProperties":false,"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"maxItems":0},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"minItems":1,"maxItems":1}}},"authoring":{"const":false}}}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"w7.actor_parking","bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false}},"producer":{},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"identity"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('membership','decided.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{space,organization}','{"type":"object","required":["resource_id","request_id","request_kind","state","occurred_at","roles","attribution","refs","actor_facts","authoring"],"properties":{"resource_id":{"type":"string","format":"uuid"},"request_id":{"type":"string","format":"uuid"},"request_kind":{"enum":["membership_application","membership_invitation"]},"state":{"enum":["accepted","approved","rejected"]},"occurred_at":{"type":"string","format":"date-time"},"roles":{"type":"array","items":{"type":"string"},"uniqueItems":true},"attribution":{"type":"object","required":["effective","member"],"properties":{"effective":{"type":"string","format":"uuid"},"member":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["display_name","handle","actor_type"],"properties":{"handle":{"type":["string","null"]},"actor_type":{"type":"string","minLength":1},"display_name":{"type":"string"}},"additionalProperties":false}},"authoring":{"type":"boolean"},"withheld_roles":{"type":"array","items":{"type":"object","required":["role","reason"],"properties":{"role":{"type":"string"},"reason":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":true},"source":"wp-not1.outcomes","bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":true}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"membership"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('platform','settings.changed.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{platform}','{"type":"object","required":["refs","authoring"],"properties":{"refs":{"type":"object","required":["subjects"],"properties":{"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"minItems":1,"maxItems":1}},"additionalProperties":false},"authoring":{"type":"boolean"}},"additionalProperties":false}','payload',DEFAULT,'{"owner":"core","destination":"public_config","producer":{},"bindings":{},"replay":{"enabled":false},"retention":{"published_max_age_seconds":604800}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('platform','role.changed.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{}','{"type":"object","required":["actor_id","attribution","occurred_at","refs","authoring","added","removed"],"properties":{"actor_id":{"type":"string","format":"uuid"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"authoring":{"type":"boolean"},"added":{"type":"array","items":{"type":"string"},"uniqueItems":true},"removed":{"type":"array","items":{"type":"string"},"uniqueItems":true}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"wp-not1.outcomes","bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"platform"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('forum','discussion.created.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","required":["attribution","occurred_at","refs","authoring","post_status"],"properties":{"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"authoring":{"type":"boolean"},"post_status":{"type":"string","enum":["draft","published","archived"]}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":true},"source":"wp-not1.outcomes","bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":true}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"forum","producer":{"route":{"intent":"createPost","match":{"entity_type":"post","parent_type":"forum_category"},"aggregate":"self"},"fact_fields":{"attribution":{"source":"attribution"},"authoring":{"source":"authoring"},"refs":{"source":"refs"},"post_status":{"source":"post_status"}}}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post','poll_voted.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","required":["actor_id","attribution","occurred_at","refs","authoring","post_id"],"properties":{"actor_id":{"type":"string","format":"uuid"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"authoring":{"type":"boolean"},"post_id":{"type":"string","format":"uuid"},"reporting":{"type":"object","required":["chain"],"properties":{"chain":{"type":["array","null"],"items":{"type":"object","required":["id","entity_type"],"properties":{"id":{"type":"string","format":"uuid"},"entity_type":{"type":"string"},"handle":{"type":"string"},"name":{"type":"string"},"post_kind":{"type":"string"},"state":{"type":"string"},"document_type":{"type":"string"},"room_kind":{"type":"string"},"poll_question":{"type":"string"},"form_title":{"type":"string"}},"additionalProperties":false}},"documents":{"type":"array","items":{"type":"object","required":["id","document_type"],"properties":{"id":{"type":"string","format":"uuid"},"document_type":{"type":"string"},"handle":{"type":"string"}},"additionalProperties":false}},"links":{"type":"array","items":{"type":"object","required":["id"],"properties":{"id":{"type":"string","format":"uuid"},"title":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["actor_type"],"properties":{"actor_type":{"type":"string"},"display_name":{"type":"string"},"alkemio":{"type":"boolean"}},"additionalProperties":false}}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"wp-not1.outcomes","bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false},"reporting":{"owner":"core","handler":"reporting","class":"fact","template_scope":"product","replay":false,"deliver_new":true}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"post"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post','poll_edited.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","required":["actor_id","attribution","occurred_at","refs","authoring","post_id"],"properties":{"actor_id":{"type":"string","format":"uuid"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"authoring":{"type":"boolean"},"post_id":{"type":"string","format":"uuid"},"affected_actor_ids":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"reporting":{"type":"object","required":["chain"],"properties":{"chain":{"type":["array","null"],"items":{"type":"object","required":["id","entity_type"],"properties":{"id":{"type":"string","format":"uuid"},"entity_type":{"type":"string"},"handle":{"type":"string"},"name":{"type":"string"},"post_kind":{"type":"string"},"state":{"type":"string"},"document_type":{"type":"string"},"room_kind":{"type":"string"},"poll_question":{"type":"string"},"form_title":{"type":"string"}},"additionalProperties":false}},"documents":{"type":"array","items":{"type":"object","required":["id","document_type"],"properties":{"id":{"type":"string","format":"uuid"},"document_type":{"type":"string"},"handle":{"type":"string"}},"additionalProperties":false}},"links":{"type":"array","items":{"type":"object","required":["id"],"properties":{"id":{"type":"string","format":"uuid"},"title":{"type":"string"}},"additionalProperties":false}}},"additionalProperties":false},"option_added":{"type":"boolean"},"actor_facts":{"type":"object","propertyNames":{"type":"string","format":"uuid"},"additionalProperties":{"type":"object","required":["actor_type"],"properties":{"actor_type":{"type":"string"},"display_name":{"type":"string"},"alkemio":{"type":"boolean"}},"additionalProperties":false}}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":false},"source":"wp-not1.outcomes","bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":false},"reporting":{"owner":"core","handler":"reporting","class":"fact","template_scope":"product","replay":false,"deliver_new":true}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"post"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('post','reaction_added.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{post}','{"type":"object","required":["actor_id","attribution","occurred_at","refs","authoring","post_id","reaction"],"properties":{"actor_id":{"type":"string","format":"uuid"},"attribution":{"type":"object","required":["effective"],"properties":{"effective":{"type":"string","format":"uuid"},"initiator":{"type":"string","format":"uuid"}},"additionalProperties":false},"occurred_at":{"type":"string","format":"date-time"},"refs":{"type":"object","required":["actors","subjects"],"properties":{"actors":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true},"subjects":{"type":"array","items":{"type":"string","format":"uuid"},"uniqueItems":true}},"additionalProperties":false},"authoring":{"type":"boolean"},"post_id":{"type":"string","format":"uuid"},"reaction":{"type":"string"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"fact","owner":"core","replay":{"enabled":true},"source":"wp-not1.outcomes","bindings":{"notifications":{"owner":"core","handler":"notifications.intake","class":"fact","template_scope":"product","replay":true}},"retention":{"until":"consumer_activation","delivery_on_activation":{"max_age":86400,"expired_outcome":"activation_age_exceeded"},"published_max_age_seconds":604800},"destination":"post"}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT),
 ('search','reindex.v1','outbox',DEFAULT,DEFAULT,DEFAULT,'{platform}','{"type":"object","required":["authoring"],"properties":{"authoring":{"type":"boolean"},"audit_id":{"type":"string","format":"uuid"}},"additionalProperties":false}','payload',DEFAULT,'{"class":"command","owner":"core","bindings":{"search-reindex":{"owner":"core","handler":"search-reindex","class":"command","template_scope":"product","replay":false}},"retention":{"published_max_age_seconds":604800}}',DEFAULT,DEFAULT,'f',DEFAULT,DEFAULT);

-- entity_type_config: types/entity_type_config.tsv, attributes/audit_category.tsv (26 rows)

-- credential_allowed_role: types/credential_allowed_role.tsv (103 rows)
WITH step_0 AS (
INSERT INTO public.entity_type_config (lifecycle_bindings,entity_type,is_actor,allowed_in_template,requires_profile,specialization_table,max_children,principal_capable,lifecycle_kind,options,api_key_live_cap,authz_audiences,authz_principal_roles,credential_wildcard,membership_entry_role,membership_invitee_role,revoke_dependents_roles,authz_kind_audiences,privilege_ceiling,creation_rules,admin_list_privilege,file_staging_grace_seconds,read_projection,read_can_rules,read_field_privileges,read_meta_fields,platform_read_fields,read_reference_privileges,authz_served_kinds,default_allowed_mime,listing_exclusions,service_profile_listing_exclusions,authz_kind_column,authz_status_column,authz_public_annotation,direct_grant_existing_role) VALUES
 (NULL,'platform','false','false','true',NULL,NULL,'false',NULL,'{"handle":"none","about_title":{"max":128,"min":3,"required":true},"upload_flows":{"avatar":{"max_file_size":15728640},"message_media":{"allowed_mime":["image/bmp","image/jpg","image/jpeg","image/x-png","image/png","image/gif","image/webp","image/avif","image/heic","image/heif","video/mp4","video/webm","video/ogg","video/quicktime","audio/mpeg","audio/ogg","audio/wav","audio/webm","audio/aac","audio/flac","application/pdf","application/vnd.ms-excel","application/vnd.openxmlformats-officedocument.spreadsheetml.sheet","application/vnd.oasis.opendocument.spreadsheet","text/csv","text/calendar","application/msword","application/vnd.openxmlformats-officedocument.wordprocessingml.document","application/vnd.oasis.opendocument.text","application/rtf","application/vnd.ms-powerpoint","application/vnd.openxmlformats-officedocument.presentationml.presentation","application/vnd.oasis.opendocument.presentation","application/vnd.ms-powerpoint.presentation.macroEnabled.12","application/vnd.openxmlformats-officedocument.presentationml.slideshow","application/vnd.ms-powerpoint.slideshow.macroEnabled.12","application/vnd.openxmlformats-officedocument.presentationml.template","application/vnd.ms-powerpoint.template.macroEnabled.12","application/vnd.oasis.opendocument.graphics"],"max_file_size":52428800}},"message_kinds":{"invitation.email.create":{"unit":"recipients"},"invitation.email.resend":{"unit":"recipients"}},"notifications":{"attempts":5,"delivery_max_age_seconds":86400,"preferences":"at_intake","activation_max_age_seconds":86400,"retention":{"activity":null,"dead_letter_days":7},"debounce_capability":"notifications","support_address_config":"notifications.organization_invitations.support_email","push":{"max_subscriptions_per_user":20,"inactive_cleanup_days":30}},"space_listing":{"privilege":"PLATFORM_LIST_SPACES","exact_total":true},"file_processing":{"stage_clock":"stage_created_at","stage_cleanup":"after_grace","stage_deadline":"from_grace","ooxml_directories":{"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":"xl/","application/vnd.openxmlformats-officedocument.wordprocessingml.document":"word/","application/vnd.openxmlformats-officedocument.presentationml.presentation":"ppt/"},"normalize_image_mimes":["image/heic","image/heif","image/webp","image/png","image/jpeg","image/jpg"]},"message_budgets":{"invitation-email-actor":{"unit":"recipients","limit":200,"scope":"actor","window":{"kind":"fixed_epoch","seconds":3600},"counts_with":["invitation.email.create","invitation.email.resend"],"exempt_roles":[]},"invitation-email-resource":{"unit":"recipients","limit":300,"scope":"resource","window":{"kind":"fixed_epoch","seconds":3600},"counts_with":["invitation.email.create","invitation.email.resend"],"exempt_roles":[]},"invitation-resend-interval":{"unit":"requests","limit":1,"scope":"recipient","window":{"kind":"min_interval","seconds":300,"sentinel":"1970-01-01T00:00:00Z"},"counts_with":["invitation.email.resend"],"exempt_roles":[]}},"audit_categories":{"email_change":{"read":{"subject_required":true},"pii_keys":["old_email","new_email"]},"identity_provisioning":{"read":{"subject_required":false,"target":"platform"},"pii_keys":["email","client_ip"]},"platform_operations":{"read":{"subject_required":false,"target":"platform"}},"space":{"read":{"subject_required":false,"target":"platform"}},"actor_parked":{"read":{"subject_required":false,"target":"platform"},"pii_keys":[]},"actor_restored":{"read":{"subject_required":false,"target":"platform"},"pii_keys":[]},"identity_reconcile":{"read":{"subject_required":false,"target":"platform"},"pii_keys":[]},"entity_tombstoned":{"read":{"subject_required":false,"target":"platform"},"pii_keys":[]},"password_change":{"read":{"subject_required":false,"target":"platform"}},"platform_role_assignment":{"read":{"subject_required":false,"target":"platform"}},"platform_user_record":{"read":{"subject_required":false,"target":"platform"}},"platform_configuration":{"read":{"subject_required":false,"target":"platform"}},"platform_resource":{"read":{"subject_required":false,"target":"platform"}},"mcp_agent_write":{"read":{"subject_required":false,"target":"platform"}},"mcp_api_key":{"read":{"subject_required":false,"target":"platform"}},"organization_administration":{"read":{"subject_required":false,"target":"platform"}},"matrix_session":{"read":{"subject_required":false,"target":"platform"}},"authentication":{"read":{"subject_required":false,"target":"platform"}},"outbox":{"read":{"subject_required":false,"target":"platform"}}},"visual_constraints":[{"name":"avatar","maxWidth":410,"minWidth":190,"maxHeight":410,"minHeight":190,"aspectRatio":1,"allowedTypes":["image/png","image/jpeg","image/jpg","image/svg+xml","image/webp","image/gif","image/avif","image/heic","image/heif"],"maxAspectRatio":1,"minAspectRatio":1},{"name":"banner","maxWidth":3840,"minWidth":1200,"maxHeight":640,"minHeight":120,"aspectRatio":10,"allowedTypes":["image/png","image/jpeg","image/jpg","image/svg+xml","image/webp","image/gif","image/avif","image/heic","image/heif"],"maxAspectRatio":10,"minAspectRatio":6},{"name":"whiteboard_preview","maxWidth":1800,"minWidth":500,"maxHeight":720,"minHeight":200,"aspectRatio":2.5,"allowedTypes":["image/png","image/jpeg","image/jpg","image/svg+xml","image/webp","image/gif","image/avif","image/heic","image/heif"],"maxAspectRatio":2.5,"minAspectRatio":2.5},{"name":"card","maxWidth":410,"minWidth":307,"maxHeight":256,"minHeight":192,"aspectRatio":1.6,"allowedTypes":["image/png","image/jpeg","image/jpg","image/svg+xml","image/webp","image/gif","image/avif","image/heic","image/heif"],"maxAspectRatio":1.6,"minAspectRatio":1.6},{"name":"banner_wide","maxWidth":2560,"minWidth":640,"maxHeight":256,"minHeight":64,"aspectRatio":10,"allowedTypes":["image/png","image/jpeg","image/jpg","image/svg+xml","image/webp","image/gif","image/avif","image/heic","image/heif"],"maxAspectRatio":10,"minAspectRatio":10},{"name":"media_gallery_image","maxWidth":8000,"minWidth":1,"maxHeight":8000,"minHeight":1,"aspectRatio":1,"allowedTypes":["image/png","image/jpeg","image/jpg","image/svg+xml","image/webp","image/gif","image/avif","image/heic","image/heif"],"maxAspectRatio":100,"minAspectRatio":0.01},{"name":"media_gallery_video","maxWidth":8000,"minWidth":1,"maxHeight":8000,"minHeight":1,"aspectRatio":1,"allowedTypes":["video/mp4","video/webm","video/ogg","video/quicktime"],"maxAspectRatio":100,"minAspectRatio":0.01}],"space_activity_policy":{"excluded_types":["whiteboard-content-modified"],"window_seconds":604800},"document_initialization":{"identity_namespace":"8e4a9730-376b-4ae9-8533-a9490481cc9c"},"activity_materialization":{"identity_namespace":"6b6ac399-3490-587c-abbd-9b142e32cc72"},"message_budget_retention":{"capability":"sweeper","older_than":"longest_declared_window"},"blueprint_reference_paths":[{"kind":"resource","path":"$.defaults[*].target"},{"kind":"resource","path":"$.references[*].target.external"},{"kind":"file","path":"$.bindings.assets.*"}]}','0',NULL,'{}','true',NULL,NULL,'{}','{}',NULL,'{}',NULL,'86400',NULL,NULL,NULL,NULL,NULL,NULL,'{}','{application/pdf,application/vnd.ms-excel,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet,application/vnd.oasis.opendocument.spreadsheet,text/csv,text/calendar,application/msword,application/vnd.openxmlformats-officedocument.wordprocessingml.document,application/vnd.oasis.opendocument.text,application/rtf,application/vnd.ms-powerpoint,application/vnd.openxmlformats-officedocument.presentationml.presentation,application/vnd.oasis.opendocument.presentation,application/vnd.ms-powerpoint.presentation.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.slideshow,application/vnd.ms-powerpoint.slideshow.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.template,application/vnd.ms-powerpoint.template.macroEnabled.12,application/vnd.oasis.opendocument.graphics,image/bmp,image/jpg,image/jpeg,image/x-png,image/png,image/gif,image/webp,image/svg+xml,image/avif,image/heic,image/heif}','{}','{}',NULL,NULL,NULL,NULL),
 (NULL,'user','true','false','true','user',NULL,'true','user','{"handle":"minted","about_title":{"max":128,"min":3,"required":true},"identity_fields":{"phone":"phone","lastName":"last_name","firstName":"first_name"},"handle_rename_requires":["UPDATE_NAMEID"],"storage":{"default_bucket":{"max_file_size":15728640}},"account_plan_by_platform_role":{"feature-beta-tester":"ACCOUNT_LICENSE_PLUS","feature-vc-campaign":"ACCOUNT_LICENSE_PLUS"}}','10','{anonymous,registered}','{}','true',NULL,NULL,'{}','{}',NULL,'{"(,platform,,CREATE,)"}','PLATFORM_LIST_USERS',NULL,('("{""(Node,\\""{User,Node,Actor}\\"",{})"",""(User,\\""{User,Node,Actor}\\"",{})"",""(Actor,\\""{User,Node,Actor}\\"",{})""}","{""({about})"",""({can})""}","{""({node},Node)"",""({actor},Actor)""}","{""({homeSpace},\\""{settings,home_space,id}\\"",settings.home_space.id,Space,t)"",""({ancestors},{ancestors},ancestors,Node,f)"",""({closestReadable},{closestReadable},closestReadable,Node,f)"",""({space},{space},space,Space,f)"",""({homepage},{homepage},homepage,Space,f)""}",{can},{},"{""(ID,\\""{\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)""}","(f,minted,f,{},{})","{""(actorType,{actorType})"",""(settings.email_contact,\\""{settings,email_contact}\\"")"",""(settings.user_contact,\\""{settings,user_contact}\\"")"",""(settings.home_space.id,\\""{settings,home_space,id}\\"")"",""(displayName,{displayName})"",""(email,{email})"",""(entityType,{entityType})"",""(firstName,{firstName})"",""(hosted,{hosted})"",""(id,{id})"",""(identityEmail,{identityEmail})"",""(keywords,{keywords})"",""(lastName,{lastName})"",""(links,{links})"",""(location,{location})"",""(memberships,{memberships})"",""(notificationPrefs,{notificationPrefs})"",""(organizations,{organizations})"",""(phone,{phone})"",""(about,{about})"",""(settings,{settings})"",""(skills,{skills})"",""(tagline,{tagline})"",""(url,{url})"",""(description,{description})"",""(avatar,{avatar})"",""(tags,{tags})"",""(avatar.file.id,\\""{avatar,file,id}\\"")"",""(avatar.file.url,\\""{avatar,file,url}\\"")"",""(avatar.file.mime,\\""{avatar,file,mime}\\"")"",""(avatar.file.size,\\""{avatar,file,size}\\"")"",""(avatar.alt,\\""{avatar,alt}\\"")"",""(links.id,\\""{links,id}\\"")"",""(links.title,\\""{links,title}\\"")"",""(links.uri,\\""{links,uri}\\"")"",""(links.description,\\""{links,description}\\"")"",""(links.role,\\""{links,role}\\"")"",""(links.sortOrder,\\""{links,sortOrder}\\"")"",""(location.city,\\""{location,city}\\"")"",""(location.country,\\""{location,country}\\"")"",""(location.addressLine1,\\""{location,addressLine1}\\"")"",""(location.addressLine2,\\""{location,addressLine2}\\"")"",""(location.stateOrProvince,\\""{location,stateOrProvince}\\"")"",""(location.postalCode,\\""{location,postalCode}\\"")"",""(location.geoLocation,\\""{location,geoLocation}\\"")"",""(location.geoLocation.latitude,\\""{location,geoLocation,latitude}\\"")"",""(location.geoLocation.longitude,\\""{location,geoLocation,longitude}\\"")"",""(location.lat,\\""{location,lat}\\"")"",""(location.lng,\\""{location,lng}\\"")"",""(closestReadable,{closestReadable})"",""(ancestors,{ancestors})"",""(space,{space})"",""(homepage,{homepage})"",""(account,{account})"",""(account.canAcceptTransfer,\\""{account,canAcceptTransfer}\\"")"",""(account.canCreate,\\""{account,canCreate}\\"")"",""(account.canCreate.allowed,\\""{account,canCreate,allowed}\\"")"",""(account.canCreate.byEntitlement,\\""{account,canCreate,byEntitlement}\\"")"",""(account.canCreate.byEntitlement.allowed,\\""{account,canCreate,byEntitlement,allowed}\\"")"",""(account.canCreate.byEntitlement.name,\\""{account,canCreate,byEntitlement,name}\\"")"",""(account.canCreate.byEntitlement.reason,\\""{account,canCreate,byEntitlement,reason}\\"")"",""(account.canCreate.byEntitlement.remaining,\\""{account,canCreate,byEntitlement,remaining}\\"")"",""(account.canCreate.kind,\\""{account,canCreate,kind}\\"")"",""(account.canCreate.reason,\\""{account,canCreate,reason}\\"")"",""(account.entitlements,\\""{account,entitlements}\\"")"",""(account.entitlements.limit,\\""{account,entitlements,limit}\\"")"",""(account.entitlements.name,\\""{account,entitlements,name}\\"")"",""(account.entitlements.usage,\\""{account,entitlements,usage}\\"")"",""(account.externalSubscriptionLinked,\\""{account,externalSubscriptionLinked}\\"")"",""(account.host,\\""{account,host}\\"")"",""(account.hosted,\\""{account,hosted}\\"")"",""(account.hosted.agents,\\""{account,hosted,agents}\\"")"",""(account.hosted.homepages,\\""{account,hosted,homepages}\\"")"",""(account.hosted.packs,\\""{account,hosted,packs}\\"")"",""(account.hosted.spaces,\\""{account,hosted,spaces}\\"")"",""(account.id,\\""{account,id}\\"")"",""(account.planAssignments,\\""{account,planAssignments}\\"")"",""(account.planAssignments.assignedAt,\\""{account,planAssignments,assignedAt}\\"")"",""(account.planAssignments.expiresAt,\\""{account,planAssignments,expiresAt}\\"")"",""(account.planAssignments.externalRef,\\""{account,planAssignments,externalRef}\\"")"",""(account.planAssignments.id,\\""{account,planAssignments,id}\\"")"",""(account.planAssignments.plan,\\""{account,planAssignments,plan}\\"")"",""(account.planAssignments.plan.autoAssignTo,\\""{account,planAssignments,plan,autoAssignTo}\\"")"",""(account.planAssignments.plan.enabled,\\""{account,planAssignments,plan,enabled}\\"")"",""(account.planAssignments.plan.entitlements,\\""{account,planAssignments,plan,entitlements}\\"")"",""(account.planAssignments.plan.entitlements.limit,\\""{account,planAssignments,plan,entitlements,limit}\\"")"",""(account.planAssignments.plan.entitlements.name,\\""{account,planAssignments,plan,entitlements,name}\\"")"",""(account.planAssignments.plan.entitlements.usage,\\""{account,planAssignments,plan,entitlements,usage}\\"")"",""(account.planAssignments.plan.id,\\""{account,planAssignments,plan,id}\\"")"",""(account.planAssignments.plan.name,\\""{account,planAssignments,plan,name}\\"")"",""(account.planAssignments.plan.pricing,\\""{account,planAssignments,plan,pricing}\\"")"",""(account.planAssignments.plan.requiresContact,\\""{account,planAssignments,plan,requiresContact}\\"")"",""(account.planAssignments.plan.scope,\\""{account,planAssignments,plan,scope}\\"")"",""(account.planAssignments.plan.sortOrder,\\""{account,planAssignments,plan,sortOrder}\\"")"",""(account.planAssignments.plan.tier,\\""{account,planAssignments,plan,tier}\\"")"",""(account.storage,\\""{account,storage}\\"")"",""(account.storage.allowedMimeTypes,\\""{account,storage,allowedMimeTypes}\\"")"",""(account.storage.can,\\""{account,storage,can}\\"")"",""(account.storage.maxFileSize,\\""{account,storage,maxFileSize}\\"")"",""(account.storage.quotaBytes,\\""{account,storage,quotaBytes}\\"")"",""(account.storage.usedBytes,\\""{account,storage,usedBytes}\\"")"",""(agents,{agents})"",""(allowed,{allowed})"",""(allowedMimeTypes,{allowedMimeTypes})"",""(alt,{alt})"",""(apiKeys,{apiKeys})"",""(apiKeys.createdAt,\\""{apiKeys,createdAt}\\"")"",""(apiKeys.expiresAt,\\""{apiKeys,expiresAt}\\"")"",""(apiKeys.id,\\""{apiKeys,id}\\"")"",""(apiKeys.lastUsedAt,\\""{apiKeys,lastUsedAt}\\"")"",""(apiKeys.lastUsedFromIp,\\""{apiKeys,lastUsedFromIp}\\"")"",""(apiKeys.name,\\""{apiKeys,name}\\"")"",""(apiKeys.revokedAt,\\""{apiKeys,revokedAt}\\"")"",""(apiKeys.scopes,\\""{apiKeys,scopes}\\"")"",""(apiKeys.status,\\""{apiKeys,status}\\"")"",""(aspectRatio,{aspectRatio})"",""(assignedAt,{assignedAt})"",""(autoAssignTo,{autoAssignTo})"",""(avatar.aspectRatio,\\""{avatar,aspectRatio}\\"")"",""(avatar.displayName,\\""{avatar,displayName}\\"")"",""(avatar.file,\\""{avatar,file}\\"")"",""(avatar.file.createdAt,\\""{avatar,file,createdAt}\\"")"",""(avatar.file.name,\\""{avatar,file,name}\\"")"",""(avatar.file.folder,\\""{avatar,file,folder}\\"")"",""(avatar.file.uploadedBy,\\""{avatar,file,uploadedBy}\\"")"",""(avatar.owner,\\""{avatar,owner}\\"")"",""(avatar.sortOrder,\\""{avatar,sortOrder}\\"")"",""(banner,{banner})"",""(banner.alt,\\""{banner,alt}\\"")"",""(banner.aspectRatio,\\""{banner,aspectRatio}\\"")"",""(banner.displayName,\\""{banner,displayName}\\"")"",""(banner.file,\\""{banner,file}\\"")"",""(banner.file.createdAt,\\""{banner,file,createdAt}\\"")"",""(banner.file.id,\\""{banner,file,id}\\"")"",""(banner.file.mime,\\""{banner,file,mime}\\"")"",""(banner.file.name,\\""{banner,file,name}\\"")"",""(banner.file.folder,\\""{banner,file,folder}\\"")"",""(banner.file.size,\\""{banner,file,size}\\"")"",""(banner.file.uploadedBy,\\""{banner,file,uploadedBy}\\"")"",""(banner.file.url,\\""{banner,file,url}\\"")"",""(banner.owner,\\""{banner,owner}\\"")"",""(banner.sortOrder,\\""{banner,sortOrder}\\"")"",""(byEntitlement,{byEntitlement})"",""(can,{can})"",""(canAcceptTransfer,{canAcceptTransfer})"",""(canCreate,{canCreate})"",""(card,{card})"",""(card.alt,\\""{card,alt}\\"")"",""(card.aspectRatio,\\""{card,aspectRatio}\\"")"",""(card.displayName,\\""{card,displayName}\\"")"",""(card.file,\\""{card,file}\\"")"",""(card.file.createdAt,\\""{card,file,createdAt}\\"")"",""(card.file.id,\\""{card,file,id}\\"")"",""(card.file.mime,\\""{card,file,mime}\\"")"",""(card.file.name,\\""{card,file,name}\\"")"",""(card.file.folder,\\""{card,file,folder}\\"")"",""(card.file.size,\\""{card,file,size}\\"")"",""(card.file.uploadedBy,\\""{card,file,uploadedBy}\\"")"",""(card.file.url,\\""{card,file,url}\\"")"",""(card.owner,\\""{card,owner}\\"")"",""(card.sortOrder,\\""{card,sortOrder}\\"")"",""(createdAt,{createdAt})"",""(credentialTypes,{credentialTypes})"",""(delete,{delete})"",""(enabled,{enabled})"",""(entitlements,{entitlements})"",""(expiresAt,{expiresAt})"",""(externalRef,{externalRef})"",""(externalSubscriptionLinked,{externalSubscriptionLinked})"",""(facets,{facets})"",""(facets.name,\\""{facets,name}\\"")"",""(facets.namespace,\\""{facets,namespace}\\"")"",""(facets.value,\\""{facets,value}\\"")"",""(file,{file})"",""(handle,{handle})"",""(homepages,{homepages})"",""(host,{host})"",""(hosted.agents,\\""{hosted,agents}\\"")"",""(hosted.homepages,\\""{hosted,homepages}\\"")"",""(hosted.packs,\\""{hosted,packs}\\"")"",""(hosted.spaces,\\""{hosted,spaces}\\"")"",""(isContactable,{isContactable})"",""(joinedAt,{joinedAt})"",""(kind,{kind})"",""(lastUsedAt,{lastUsedAt})"",""(lastUsedFromIp,{lastUsedFromIp})"",""(limit,{limit})"",""(links.file,\\""{links,file}\\"")"",""(links.file.createdAt,\\""{links,file,createdAt}\\"")"",""(links.file.id,\\""{links,file,id}\\"")"",""(links.file.mime,\\""{links,file,mime}\\"")"",""(links.file.name,\\""{links,file,name}\\"")"",""(links.file.folder,\\""{links,file,folder}\\"")"",""(links.file.size,\\""{links,file,size}\\"")"",""(links.file.uploadedBy,\\""{links,file,uploadedBy}\\"")"",""(links.file.url,\\""{links,file,url}\\"")"",""(maxFileSize,{maxFileSize})"",""(memberships.joinedAt,\\""{memberships,joinedAt}\\"")"",""(memberships.roles,\\""{memberships,roles}\\"")"",""(memberships.space,\\""{memberships,space}\\"")"",""(message,{message})"",""(mime,{mime})"",""(name,{name})"",""(namespace,{namespace})"",""(oidcProviders,{oidcProviders})"",""(organization,{organization})"",""(organizations.organization,\\""{organizations,organization}\\"")"",""(organizations.roles,\\""{organizations,roles}\\"")"",""(owner,{owner})"",""(packs,{packs})"",""(plan,{plan})"",""(planAssignments,{planAssignments})"",""(pricing,{pricing})"",""(privileges,{privileges})"",""(quotaBytes,{quotaBytes})"",""(reason,{reason})"",""(folder,{folder})"",""(remaining,{remaining})"",""(requiresContact,{requiresContact})"",""(revokedAt,{revokedAt})"",""(role,{role})"",""(roles,{roles})"",""(scope,{scope})"",""(scopes,{scopes})"",""(serviceProfile,{serviceProfile})"",""(size,{size})"",""(sortOrder,{sortOrder})"",""(spaces,{spaces})"",""(status,{status})"",""(storage,{storage})"",""(tier,{tier})"",""(title,{title})"",""(update,{update})"",""(uploadedBy,{uploadedBy})"",""(uri,{uri})"",""(usage,{usage})"",""(usedBytes,{usedBytes})"",""(value,{value})""}",{},"{""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='user_settings')::text||',{settings},\\""{Details,settings}\\"",setting)""}","{""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='keywords')::text||',{keywords},\\""{Details,actor,keywords}\\"",choice_set)"",""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='skills')::text||',{skills},\\""{Details,actor,skills}\\"",choice_set)"",""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='tags')::text||',{tags},{Tags},choice_set)""}",)')::public.authz_read_projection,'{"(,read,{READ},,{Actor})","(,update,{UPDATE},,{Actor})","(,delete,{DELETE},,{Actor})","(,message,{CREATE_MESSAGE},,\"{Actor,User}\")","(,invite,{INVITE},,{Actor})","(,readPII,{READ_USER_PII},,)"}','{"(about,READ_META)","(account,READ_ACTOR_ACCOUNT)","(actorType,READ_META)","(ancestors,READ_META)","(apiKeys,READ_USER_AUTHENTICATION)","(assistant_capabilities,READ_USER_SETTINGS)","(avatar,READ_META)","(avatar.alt,READ_META)","(avatar.file.id,READ_META)","(avatar.file.mime,READ_META)","(avatar.file.size,READ_META)","(avatar.file.url,READ_META)","(closestReadable,READ_META)","(credentialTypes,READ_USER_AUTHENTICATION)","(description,READ_META)","(displayName,READ_META)","(email,READ_USER_PII)","(entityType,READ_META)","(firstName,READ)","(homepage,READ_META)","(hosted,READ_USERS)","(id,READ_META)","(identityEmail,READ_USER_PII)","(keywords,READ_META)","(lastName,READ)","(links,READ_META)","(links.description,READ_META)","(links.id,READ_META)","(links.role,READ_META)","(links.sortOrder,READ_META)","(links.title,READ_META)","(links.uri,READ_META)","(location,READ_META)","(location.addressLine1,READ_USER_SETTINGS)","(location.addressLine2,READ_USER_SETTINGS)","(location.city,READ_META)","(location.country,READ_META)","(location.geoLocation,READ_META)","(location.geoLocation.latitude,READ_META)","(location.geoLocation.longitude,READ_META)","(location.lat,READ_META)","(location.lng,READ_META)","(location.postalCode,READ_USER_SETTINGS)","(location.stateOrProvince,READ_USER_SETTINGS)","(memberships,READ_USERS)","(notificationPrefs,READ_USER_SETTINGS)","(oidcProviders,READ_USER_AUTHENTICATION)","(organizations,READ_USERS)","(phone,READ_USER_PII)","(settings,READ_USER_SETTINGS)","(settings.email_contact,READ_USER_SETTINGS)","(settings.user_contact,READ_USER_SETTINGS)","(settings.home_space.id,READ_USER_SETTINGS)","(skills,READ_META)","(space,READ_META)","(tagline,READ_META)","(tags,READ_META)","(url,READ_META)","(actors,READ_USERS)"}',NULL,'{memberships,organizations,actors,hosted}','{"(account,no_requirement,)","(ancestors,privilege,READ_META)","(closestReadable,privilege,READ)","(homepage,privilege,READ_META)","(hosted,no_requirement,)","(memberships,privilege,READ_META)","(organizations,privilege,READ_META)","(settings.home_space.id,privilege,READ)","(space,privilege,READ_META)"}','{}','{application/pdf,application/vnd.ms-excel,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet,application/vnd.oasis.opendocument.spreadsheet,text/csv,text/calendar,application/msword,application/vnd.openxmlformats-officedocument.wordprocessingml.document,application/vnd.oasis.opendocument.text,application/rtf,application/vnd.ms-powerpoint,application/vnd.openxmlformats-officedocument.presentationml.presentation,application/vnd.oasis.opendocument.presentation,application/vnd.ms-powerpoint.presentation.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.slideshow,application/vnd.ms-powerpoint.slideshow.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.template,application/vnd.ms-powerpoint.template.macroEnabled.12,application/vnd.oasis.opendocument.graphics,image/bmp,image/jpg,image/jpeg,image/x-png,image/png,image/gif,image/webp,image/svg+xml,image/avif,image/heic,image/heif}','{}','{search,directory,members,mentions}',NULL,'status',NULL,NULL),
 (NULL,'organization','true','false','true','organization',NULL,'true','organization:status','{"handle":"minted","about_title":{"max":128,"min":3,"required":true},"identity_fields":{"domain":"domain","website":"website","legalName":"legal_name","contactEmail":"contact_email"},"handle_rename_requires":["UPDATE_NAMEID"],"unique_display_name":{"reason":"organizations are selected by name; duplicates cause confusion and impersonation"},"storage":{"default_bucket":{"max_file_size":15728640}},"application_message_max_length":512}','0','{anonymous,registered}','{}','true','associate',NULL,'{}','{}',NULL,'{"(,platform,,CREATE_ORGANIZATION,)"}','PLATFORM_LIST_ORGANIZATIONS',NULL,('("{""(Node,\\""{Organization,Node,Actor}\\"",{})"",""(Organization,\\""{Organization,Node,Actor}\\"",{})"",""(Actor,\\""{Organization,Node,Actor}\\"",{})""}","{""({about})"",""({can})""}","{""({node},Node)"",""({actor},Actor)""}","{""({ancestors},{ancestors},ancestors,Node,f)"",""({closestReadable},{closestReadable},closestReadable,Node,f)"",""({space},{space},space,Space,f)"",""({homepage},{homepage},homepage,Space,f)""}",{can},{},"{""(ID,\\""{\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)""}","(f,minted,f,{},{})","{""(associateCount,{associateCount})"",""(associates,{associates})"",""(avatar,{avatar})"",""(capabilities,{capabilities})"",""(contactEmail,{contactEmail})"",""(description,{description})"",""(displayName,{displayName})"",""(domain,{domain})"",""(hosted,{hosted})"",""(legalName,{legalName})"",""(links,{links})"",""(location,{location})"",""(settings,{settings})"",""(spacesLed,{spacesLed})"",""(spacesMemberOf,{spacesMemberOf})"",""(tagline,{tagline})"",""(tags,{tags})"",""(url,{url})"",""(verification,{verification})"",""(website,{website})"",""(closestReadable,{closestReadable})"",""(ancestors,{ancestors})"",""(space,{space})"",""(homepage,{homepage})"",""(about,{about})"",""(account,{account})"",""(account.canAcceptTransfer,\\""{account,canAcceptTransfer}\\"")"",""(account.canCreate,\\""{account,canCreate}\\"")"",""(account.canCreate.allowed,\\""{account,canCreate,allowed}\\"")"",""(account.canCreate.byEntitlement,\\""{account,canCreate,byEntitlement}\\"")"",""(account.canCreate.byEntitlement.allowed,\\""{account,canCreate,byEntitlement,allowed}\\"")"",""(account.canCreate.byEntitlement.name,\\""{account,canCreate,byEntitlement,name}\\"")"",""(account.canCreate.byEntitlement.reason,\\""{account,canCreate,byEntitlement,reason}\\"")"",""(account.canCreate.byEntitlement.remaining,\\""{account,canCreate,byEntitlement,remaining}\\"")"",""(account.canCreate.kind,\\""{account,canCreate,kind}\\"")"",""(account.canCreate.reason,\\""{account,canCreate,reason}\\"")"",""(account.entitlements,\\""{account,entitlements}\\"")"",""(account.entitlements.limit,\\""{account,entitlements,limit}\\"")"",""(account.entitlements.name,\\""{account,entitlements,name}\\"")"",""(account.entitlements.usage,\\""{account,entitlements,usage}\\"")"",""(account.externalSubscriptionLinked,\\""{account,externalSubscriptionLinked}\\"")"",""(account.host,\\""{account,host}\\"")"",""(account.hosted,\\""{account,hosted}\\"")"",""(account.hosted.agents,\\""{account,hosted,agents}\\"")"",""(account.hosted.homepages,\\""{account,hosted,homepages}\\"")"",""(account.hosted.packs,\\""{account,hosted,packs}\\"")"",""(account.hosted.spaces,\\""{account,hosted,spaces}\\"")"",""(account.id,\\""{account,id}\\"")"",""(account.planAssignments,\\""{account,planAssignments}\\"")"",""(account.planAssignments.assignedAt,\\""{account,planAssignments,assignedAt}\\"")"",""(account.planAssignments.expiresAt,\\""{account,planAssignments,expiresAt}\\"")"",""(account.planAssignments.externalRef,\\""{account,planAssignments,externalRef}\\"")"",""(account.planAssignments.id,\\""{account,planAssignments,id}\\"")"",""(account.planAssignments.plan,\\""{account,planAssignments,plan}\\"")"",""(account.planAssignments.plan.autoAssignTo,\\""{account,planAssignments,plan,autoAssignTo}\\"")"",""(account.planAssignments.plan.enabled,\\""{account,planAssignments,plan,enabled}\\"")"",""(account.planAssignments.plan.entitlements,\\""{account,planAssignments,plan,entitlements}\\"")"",""(account.planAssignments.plan.entitlements.limit,\\""{account,planAssignments,plan,entitlements,limit}\\"")"",""(account.planAssignments.plan.entitlements.name,\\""{account,planAssignments,plan,entitlements,name}\\"")"",""(account.planAssignments.plan.entitlements.usage,\\""{account,planAssignments,plan,entitlements,usage}\\"")"",""(account.planAssignments.plan.id,\\""{account,planAssignments,plan,id}\\"")"",""(account.planAssignments.plan.name,\\""{account,planAssignments,plan,name}\\"")"",""(account.planAssignments.plan.pricing,\\""{account,planAssignments,plan,pricing}\\"")"",""(account.planAssignments.plan.requiresContact,\\""{account,planAssignments,plan,requiresContact}\\"")"",""(account.planAssignments.plan.scope,\\""{account,planAssignments,plan,scope}\\"")"",""(account.planAssignments.plan.sortOrder,\\""{account,planAssignments,plan,sortOrder}\\"")"",""(account.planAssignments.plan.tier,\\""{account,planAssignments,plan,tier}\\"")"",""(account.storage,\\""{account,storage}\\"")"",""(account.storage.allowedMimeTypes,\\""{account,storage,allowedMimeTypes}\\"")"",""(account.storage.can,\\""{account,storage,can}\\"")"",""(account.storage.maxFileSize,\\""{account,storage,maxFileSize}\\"")"",""(account.storage.quotaBytes,\\""{account,storage,quotaBytes}\\"")"",""(account.storage.usedBytes,\\""{account,storage,usedBytes}\\"")"",""(actorType,{actorType})"",""(admins,{admins})"",""(agents,{agents})"",""(allowed,{allowed})"",""(allowedMimeTypes,{allowedMimeTypes})"",""(alt,{alt})"",""(aspectRatio,{aspectRatio})"",""(assignedAt,{assignedAt})"",""(autoAssignTo,{autoAssignTo})"",""(availableEvents,{availableEvents})"",""(avatar.alt,\\""{avatar,alt}\\"")"",""(avatar.aspectRatio,\\""{avatar,aspectRatio}\\"")"",""(avatar.displayName,\\""{avatar,displayName}\\"")"",""(avatar.file,\\""{avatar,file}\\"")"",""(avatar.file.createdAt,\\""{avatar,file,createdAt}\\"")"",""(avatar.file.id,\\""{avatar,file,id}\\"")"",""(avatar.file.mime,\\""{avatar,file,mime}\\"")"",""(avatar.file.name,\\""{avatar,file,name}\\"")"",""(avatar.file.folder,\\""{avatar,file,folder}\\"")"",""(avatar.file.size,\\""{avatar,file,size}\\"")"",""(avatar.file.uploadedBy,\\""{avatar,file,uploadedBy}\\"")"",""(avatar.file.url,\\""{avatar,file,url}\\"")"",""(avatar.owner,\\""{avatar,owner}\\"")"",""(avatar.sortOrder,\\""{avatar,sortOrder}\\"")"",""(banner,{banner})"",""(banner.alt,\\""{banner,alt}\\"")"",""(banner.aspectRatio,\\""{banner,aspectRatio}\\"")"",""(banner.displayName,\\""{banner,displayName}\\"")"",""(banner.file,\\""{banner,file}\\"")"",""(banner.file.createdAt,\\""{banner,file,createdAt}\\"")"",""(banner.file.id,\\""{banner,file,id}\\"")"",""(banner.file.mime,\\""{banner,file,mime}\\"")"",""(banner.file.name,\\""{banner,file,name}\\"")"",""(banner.file.folder,\\""{banner,file,folder}\\"")"",""(banner.file.size,\\""{banner,file,size}\\"")"",""(banner.file.uploadedBy,\\""{banner,file,uploadedBy}\\"")"",""(banner.file.url,\\""{banner,file,url}\\"")"",""(banner.owner,\\""{banner,owner}\\"")"",""(banner.sortOrder,\\""{banner,sortOrder}\\"")"",""(byEntitlement,{byEntitlement})"",""(can,{can})"",""(applicationForm,{applicationForm})"",""(membership,{membership})"",""(membership.status,\\""{membership,status}\\"")"",""(canAcceptTransfer,{canAcceptTransfer})"",""(canCreate,{canCreate})"",""(card,{card})"",""(card.alt,\\""{card,alt}\\"")"",""(card.aspectRatio,\\""{card,aspectRatio}\\"")"",""(card.displayName,\\""{card,displayName}\\"")"",""(card.file,\\""{card,file}\\"")"",""(card.file.createdAt,\\""{card,file,createdAt}\\"")"",""(card.file.id,\\""{card,file,id}\\"")"",""(card.file.mime,\\""{card,file,mime}\\"")"",""(card.file.name,\\""{card,file,name}\\"")"",""(card.file.folder,\\""{card,file,folder}\\"")"",""(card.file.size,\\""{card,file,size}\\"")"",""(card.file.uploadedBy,\\""{card,file,uploadedBy}\\"")"",""(card.file.url,\\""{card,file,url}\\"")"",""(card.owner,\\""{card,owner}\\"")"",""(card.sortOrder,\\""{card,sortOrder}\\"")"",""(createdAt,{createdAt})"",""(delete,{delete})"",""(enabled,{enabled})"",""(entitlements,{entitlements})"",""(entityType,{entityType})"",""(expiresAt,{expiresAt})"",""(externalRef,{externalRef})"",""(externalSubscriptionLinked,{externalSubscriptionLinked})"",""(facets,{facets})"",""(facets.name,\\""{facets,name}\\"")"",""(facets.namespace,\\""{facets,namespace}\\"")"",""(facets.value,\\""{facets,value}\\"")"",""(file,{file})"",""(handle,{handle})"",""(homepages,{homepages})"",""(host,{host})"",""(hosted.agents,\\""{hosted,agents}\\"")"",""(hosted.homepages,\\""{hosted,homepages}\\"")"",""(hosted.packs,\\""{hosted,packs}\\"")"",""(hosted.spaces,\\""{hosted,spaces}\\"")"",""(id,{id})"",""(kind,{kind})"",""(limit,{limit})"",""(links.description,\\""{links,description}\\"")"",""(links.file,\\""{links,file}\\"")"",""(links.file.createdAt,\\""{links,file,createdAt}\\"")"",""(links.file.id,\\""{links,file,id}\\"")"",""(links.file.mime,\\""{links,file,mime}\\"")"",""(links.file.name,\\""{links,file,name}\\"")"",""(links.file.folder,\\""{links,file,folder}\\"")"",""(links.file.size,\\""{links,file,size}\\"")"",""(links.file.uploadedBy,\\""{links,file,uploadedBy}\\"")"",""(links.file.url,\\""{links,file,url}\\"")"",""(links.id,\\""{links,id}\\"")"",""(links.role,\\""{links,role}\\"")"",""(links.sortOrder,\\""{links,sortOrder}\\"")"",""(links.title,\\""{links,title}\\"")"",""(links.uri,\\""{links,uri}\\"")"",""(maxFileSize,{maxFileSize})"",""(message,{message})"",""(mime,{mime})"",""(name,{name})"",""(namespace,{namespace})"",""(notificationPrefs,{notificationPrefs})"",""(owner,{owner})"",""(owners,{owners})"",""(packs,{packs})"",""(plan,{plan})"",""(planAssignments,{planAssignments})"",""(pricing,{pricing})"",""(privileges,{privileges})"",""(quotaBytes,{quotaBytes})"",""(reason,{reason})"",""(folder,{folder})"",""(remaining,{remaining})"",""(requiresContact,{requiresContact})"",""(role,{role})"",""(scope,{scope})"",""(size,{size})"",""(sortOrder,{sortOrder})"",""(spaces,{spaces})"",""(storage,{storage})"",""(tier,{tier})"",""(title,{title})"",""(update,{update})"",""(uploadedBy,{uploadedBy})"",""(uri,{uri})"",""(usage,{usage})"",""(usedBytes,{usedBytes})"",""(value,{value})""}",{},"{""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='org_settings')::text||',{settings},\\""{Details,settings}\\"",setting)""}","{""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='capabilities')::text||',{capabilities},\\""{Details,actor,capabilities}\\"",choice_set)"",""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='keywords')::text||',{keywords},\\""{Details,actor,keywords}\\"",choice_set)"",""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='tags')::text||',{tags},{Tags},choice_set)""}",)')::public.authz_read_projection,'{"(,read,{READ},,{Actor})","(,update,{UPDATE},,{Actor})","(,delete,{DELETE},,{Actor})","(,message,{CREATE_MESSAGE},,\"{Actor,Organization}\")","(,invite,{INVITE},,\"{Actor,Organization}\")","(,readPII,{READ_USER_PII},,)","(,join,,\"{\"\"(self,READ)\"\"}\",\"{Actor,Organization}\")","(,apply,,\"{\"\"(self,APPLY)\"\"}\",\"{Actor,Organization}\")"}','{"(account,READ_ACTOR_ACCOUNT)","(ancestors,READ_META)","(applicationForm,READ)","(associateCount,READ)","(associates,READ_USERS)","(avatar,READ_META)","(can,READ_META)","(capabilities,READ_META)","(closestReadable,READ_META)","(contactEmail,READ_ORGANIZATION_DETAILS)","(description,READ_META)","(displayName,READ_META)","(domain,READ_ORGANIZATION_DETAILS)","(homepage,READ_META)","(hosted,READ_USERS)","(legalName,UPDATE)","(links,READ_META)","(location,READ_META)","(membership,READ)","(membership.status,READ_META)","(settings,UPDATE)","(space,READ_META)","(spacesLed,READ)","(spacesMemberOf,READ)","(tagline,READ_META)","(tags,READ_META)","(url,READ_META)","(verification,READ_ORGANIZATION_DETAILS)","(website,READ_ORGANIZATION_DETAILS)","(admins,READ_USERS)","(owners,READ_USERS)"}',NULL,'{associates,admins,owners,hosted}','{"(account,no_requirement,)","(ancestors,privilege,READ_META)","(associates,privilege,READ)","(closestReadable,privilege,READ)","(homepage,privilege,READ_META)","(hosted,no_requirement,)","(space,privilege,READ_META)","(spacesLed,privilege,READ_META)","(spacesMemberOf,privilege,READ_META)","(admins,privilege,READ)","(owners,privilege,READ)"}','{}','{application/pdf,application/vnd.ms-excel,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet,application/vnd.oasis.opendocument.spreadsheet,text/csv,text/calendar,application/msword,application/vnd.openxmlformats-officedocument.wordprocessingml.document,application/vnd.oasis.opendocument.text,application/rtf,application/vnd.ms-powerpoint,application/vnd.openxmlformats-officedocument.presentationml.presentation,application/vnd.oasis.opendocument.presentation,application/vnd.ms-powerpoint.presentation.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.slideshow,application/vnd.ms-powerpoint.slideshow.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.template,application/vnd.ms-powerpoint.template.macroEnabled.12,application/vnd.oasis.opendocument.graphics,image/bmp,image/jpg,image/jpeg,image/x-png,image/png,image/gif,image/webp,image/svg+xml,image/avif,image/heic,image/heif}','{}','{}',NULL,'status',NULL,'associate'),
 (NULL,'virtual_contributor','true','false','true','agent',NULL,'true','agent','{"handle":"minted","about_title":{"max":128,"min":3,"required":true},"entitlement":{"vc":["account-virtual-contributor"]},"identity_fields":{},"creation_defaults":{"kind":"vc","listed":true,"settings":{"data_access_mode":"space_profile_and_contents","interaction_modes":["discussion-tagging"]},"platform_settings":{"prompt_graph_editing_enabled":false},"knowledge_display_name":"Knowledge Base","discovery_scope":"own_organization"},"handle_rename_requires":["UPDATE_NAMEID"],"field_writes":{"listed":{"privilege":"UPDATE"},"discovery_scope":{"privilege":"UPDATE"}},"storage":{"default_bucket":{"max_file_size":15728640}}}','0','{anonymous,registered}','{}','true',NULL,NULL,'{}','{}',NULL,'{"(,account,,CREATE_VIRTUAL,)"}','PLATFORM_LIST_VIRTUAL_CONTRIBUTORS',NULL,('("{""(Node,\\""{Agent,Node,Actor}\\"",{})"",""(Agent,\\""{Agent,Node,Actor}\\"",{})"",""(Actor,\\""{Agent,Node,Actor}\\"",{})""}","{""({about})"",""({can})""}","{""({node},Node)"",""({actor},Actor)""}","{""({ancestors},{ancestors},ancestors,Node,f)"",""({closestReadable},{closestReadable},closestReadable,Node,f)"",""({space},{space},space,Space,f)"",""({homepage},{homepage},homepage,Space,f)""}",{can},{},"{""(ID,\\""{\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)""}","(f,minted,f,{},{})","{""(account,{account})"",""(engine,{engine})"",""(keywords,{keywords})"",""(kind,{kind})"",""(knowledge,{knowledge})"",""(knowledgeContentsVisible,{knowledgeContentsVisible})"",""(knowledgeDescription,{knowledgeDescription})"",""(knowledgeKind,{knowledgeKind})"",""(links,{links})"",""(location,{location})"",""(memberships,{memberships})"",""(modelCard,{modelCard})"",""(closestReadable,{closestReadable})"",""(ancestors,{ancestors})"",""(space,{space})"",""(homepage,{homepage})"",""(about,{about})"",""(account.canAcceptTransfer,\\""{account,canAcceptTransfer}\\"")"",""(account.canCreate,\\""{account,canCreate}\\"")"",""(account.canCreate.allowed,\\""{account,canCreate,allowed}\\"")"",""(account.canCreate.byEntitlement,\\""{account,canCreate,byEntitlement}\\"")"",""(account.canCreate.byEntitlement.allowed,\\""{account,canCreate,byEntitlement,allowed}\\"")"",""(account.canCreate.byEntitlement.name,\\""{account,canCreate,byEntitlement,name}\\"")"",""(account.canCreate.byEntitlement.reason,\\""{account,canCreate,byEntitlement,reason}\\"")"",""(account.canCreate.byEntitlement.remaining,\\""{account,canCreate,byEntitlement,remaining}\\"")"",""(account.canCreate.kind,\\""{account,canCreate,kind}\\"")"",""(account.canCreate.reason,\\""{account,canCreate,reason}\\"")"",""(account.entitlements,\\""{account,entitlements}\\"")"",""(account.entitlements.limit,\\""{account,entitlements,limit}\\"")"",""(account.entitlements.name,\\""{account,entitlements,name}\\"")"",""(account.entitlements.usage,\\""{account,entitlements,usage}\\"")"",""(account.externalSubscriptionLinked,\\""{account,externalSubscriptionLinked}\\"")"",""(account.host,\\""{account,host}\\"")"",""(account.hosted,\\""{account,hosted}\\"")"",""(account.hosted.agents,\\""{account,hosted,agents}\\"")"",""(account.hosted.homepages,\\""{account,hosted,homepages}\\"")"",""(account.hosted.packs,\\""{account,hosted,packs}\\"")"",""(account.hosted.spaces,\\""{account,hosted,spaces}\\"")"",""(account.id,\\""{account,id}\\"")"",""(account.planAssignments,\\""{account,planAssignments}\\"")"",""(account.planAssignments.assignedAt,\\""{account,planAssignments,assignedAt}\\"")"",""(account.planAssignments.expiresAt,\\""{account,planAssignments,expiresAt}\\"")"",""(account.planAssignments.externalRef,\\""{account,planAssignments,externalRef}\\"")"",""(account.planAssignments.id,\\""{account,planAssignments,id}\\"")"",""(account.planAssignments.plan,\\""{account,planAssignments,plan}\\"")"",""(account.planAssignments.plan.autoAssignTo,\\""{account,planAssignments,plan,autoAssignTo}\\"")"",""(account.planAssignments.plan.enabled,\\""{account,planAssignments,plan,enabled}\\"")"",""(account.planAssignments.plan.entitlements,\\""{account,planAssignments,plan,entitlements}\\"")"",""(account.planAssignments.plan.entitlements.limit,\\""{account,planAssignments,plan,entitlements,limit}\\"")"",""(account.planAssignments.plan.entitlements.name,\\""{account,planAssignments,plan,entitlements,name}\\"")"",""(account.planAssignments.plan.entitlements.usage,\\""{account,planAssignments,plan,entitlements,usage}\\"")"",""(account.planAssignments.plan.id,\\""{account,planAssignments,plan,id}\\"")"",""(account.planAssignments.plan.name,\\""{account,planAssignments,plan,name}\\"")"",""(account.planAssignments.plan.pricing,\\""{account,planAssignments,plan,pricing}\\"")"",""(account.planAssignments.plan.requiresContact,\\""{account,planAssignments,plan,requiresContact}\\"")"",""(account.planAssignments.plan.scope,\\""{account,planAssignments,plan,scope}\\"")"",""(account.planAssignments.plan.sortOrder,\\""{account,planAssignments,plan,sortOrder}\\"")"",""(account.planAssignments.plan.tier,\\""{account,planAssignments,plan,tier}\\"")"",""(account.storage,\\""{account,storage}\\"")"",""(account.storage.allowedMimeTypes,\\""{account,storage,allowedMimeTypes}\\"")"",""(account.storage.can,\\""{account,storage,can}\\"")"",""(account.storage.maxFileSize,\\""{account,storage,maxFileSize}\\"")"",""(account.storage.quotaBytes,\\""{account,storage,quotaBytes}\\"")"",""(account.storage.usedBytes,\\""{account,storage,usedBytes}\\"")"",""(actor,{actor})"",""(actorType,{actorType})"",""(additionalTechnicalDetails,{additionalTechnicalDetails})"",""(agents,{agents})"",""(aiEngine,{aiEngine})"",""(allowed,{allowed})"",""(allowedMimeTypes,{allowedMimeTypes})"",""(alt,{alt})"",""(answers,{answers})"",""(areAnswersRestrictedToBodyOfKnowledge,{areAnswersRestrictedToBodyOfKnowledge})"",""(aspectRatio,{aspectRatio})"",""(assignedAt,{assignedAt})"",""(attestation,{attestation})"",""(autoAssignTo,{autoAssignTo})"",""(availableEvents,{availableEvents})"",""(avatar,{avatar})"",""(avatar.alt,\\""{avatar,alt}\\"")"",""(avatar.aspectRatio,\\""{avatar,aspectRatio}\\"")"",""(avatar.displayName,\\""{avatar,displayName}\\"")"",""(avatar.file,\\""{avatar,file}\\"")"",""(avatar.file.createdAt,\\""{avatar,file,createdAt}\\"")"",""(avatar.file.id,\\""{avatar,file,id}\\"")"",""(avatar.file.mime,\\""{avatar,file,mime}\\"")"",""(avatar.file.name,\\""{avatar,file,name}\\"")"",""(avatar.file.folder,\\""{avatar,file,folder}\\"")"",""(avatar.file.size,\\""{avatar,file,size}\\"")"",""(avatar.file.uploadedBy,\\""{avatar,file,uploadedBy}\\"")"",""(avatar.file.url,\\""{avatar,file,url}\\"")"",""(avatar.owner,\\""{avatar,owner}\\"")"",""(avatar.sortOrder,\\""{avatar,sortOrder}\\"")"",""(banner,{banner})"",""(banner.alt,\\""{banner,alt}\\"")"",""(banner.aspectRatio,\\""{banner,aspectRatio}\\"")"",""(banner.displayName,\\""{banner,displayName}\\"")"",""(banner.file,\\""{banner,file}\\"")"",""(banner.file.createdAt,\\""{banner,file,createdAt}\\"")"",""(banner.file.id,\\""{banner,file,id}\\"")"",""(banner.file.mime,\\""{banner,file,mime}\\"")"",""(banner.file.name,\\""{banner,file,name}\\"")"",""(banner.file.folder,\\""{banner,file,folder}\\"")"",""(banner.file.size,\\""{banner,file,size}\\"")"",""(banner.file.uploadedBy,\\""{banner,file,uploadedBy}\\"")"",""(banner.file.url,\\""{banner,file,url}\\"")"",""(banner.owner,\\""{banner,owner}\\"")"",""(banner.sortOrder,\\""{banner,sortOrder}\\"")"",""(byEntitlement,{byEntitlement})"",""(can,{can})"",""(canAcceptTransfer,{canAcceptTransfer})"",""(canAccessWebWhenAnswering,{canAccessWebWhenAnswering})"",""(canCreate,{canCreate})"",""(capabilities,{capabilities})"",""(capabilities.description,\\""{capabilities,description}\\"")"",""(capabilities.displayName,\\""{capabilities,displayName}\\"")"",""(capabilities.kind,\\""{capabilities,kind}\\"")"",""(capabilities.name,\\""{capabilities,name}\\"")"",""(card,{card})"",""(card.alt,\\""{card,alt}\\"")"",""(card.aspectRatio,\\""{card,aspectRatio}\\"")"",""(card.displayName,\\""{card,displayName}\\"")"",""(card.file,\\""{card,file}\\"")"",""(card.file.createdAt,\\""{card,file,createdAt}\\"")"",""(card.file.id,\\""{card,file,id}\\"")"",""(card.file.mime,\\""{card,file,mime}\\"")"",""(card.file.name,\\""{card,file,name}\\"")"",""(card.file.folder,\\""{card,file,folder}\\"")"",""(card.file.size,\\""{card,file,size}\\"")"",""(card.file.uploadedBy,\\""{card,file,uploadedBy}\\"")"",""(card.file.url,\\""{card,file,url}\\"")"",""(card.owner,\\""{card,owner}\\"")"",""(card.sortOrder,\\""{card,sortOrder}\\"")"",""(claims,{claims})"",""(config,{config})"",""(createdAt,{createdAt})"",""(createdBy,{createdBy})"",""(decidedAt,{decidedAt})"",""(decidedBy,{decidedBy})"",""(delete,{delete})"",""(description,{description})"",""(direction,{direction})"",""(displayName,{displayName})"",""(email,{email})"",""(enabled,{enabled})"",""(engine.additionalTechnicalDetails,\\""{engine,additionalTechnicalDetails}\\"")"",""(engine.areAnswersRestrictedToBodyOfKnowledge,\\""{engine,areAnswersRestrictedToBodyOfKnowledge}\\"")"",""(engine.canAccessWebWhenAnswering,\\""{engine,canAccessWebWhenAnswering}\\"")"",""(engine.capabilities,\\""{engine,capabilities}\\"")"",""(engine.displayName,\\""{engine,displayName}\\"")"",""(engine.enabled,\\""{engine,enabled}\\"")"",""(engine.hostingLocation,\\""{engine,hostingLocation}\\"")"",""(engine.isExternal,\\""{engine,isExternal}\\"")"",""(engine.isInteractionDataUsedForTraining,\\""{engine,isInteractionDataUsedForTraining}\\"")"",""(engine.isUsingOpenWeightsModel,\\""{engine,isUsingOpenWeightsModel}\\"")"",""(engine.name,\\""{engine,name}\\"")"",""(entitlements,{entitlements})"",""(entityType,{entityType})"",""(expiresAt,{expiresAt})"",""(externalRef,{externalRef})"",""(externalSubscriptionLinked,{externalSubscriptionLinked})"",""(facets,{facets})"",""(facets.name,\\""{facets,name}\\"")"",""(facets.namespace,\\""{facets,namespace}\\"")"",""(facets.value,\\""{facets,value}\\"")"",""(file,{file})"",""(flags,{flags})"",""(format,{format})"",""(handle,{handle})"",""(homepages,{homepages})"",""(host,{host})"",""(hosted,{hosted})"",""(hostingLocation,{hostingLocation})"",""(id,{id})"",""(isExternal,{isExternal})"",""(isInteractionDataUsedForTraining,{isInteractionDataUsedForTraining})"",""(isUsageMonitoredByAlkemio,{isUsageMonitoredByAlkemio})"",""(isUsingOpenWeightsModel,{isUsingOpenWeightsModel})"",""(issuedAt,{issuedAt})"",""(issuer,{issuer})"",""(issuerExternal,{issuerExternal})"",""(joinedAt,{joinedAt})"",""(knowledgeIngestedAt,{knowledgeIngestedAt})"",""(language,{language})"",""(limit,{limit})"",""(links.description,\\""{links,description}\\"")"",""(links.file,\\""{links,file}\\"")"",""(links.file.createdAt,\\""{links,file,createdAt}\\"")"",""(links.file.id,\\""{links,file,id}\\"")"",""(links.file.mime,\\""{links,file,mime}\\"")"",""(links.file.name,\\""{links,file,name}\\"")"",""(links.file.folder,\\""{links,file,folder}\\"")"",""(links.file.size,\\""{links,file,size}\\"")"",""(links.file.uploadedBy,\\""{links,file,uploadedBy}\\"")"",""(links.file.url,\\""{links,file,url}\\"")"",""(links.id,\\""{links,id}\\"")"",""(links.role,\\""{links,role}\\"")"",""(links.sortOrder,\\""{links,sortOrder}\\"")"",""(links.title,\\""{links,title}\\"")"",""(links.uri,\\""{links,uri}\\"")"",""(listed,{listed})"",""(maxFileSize,{maxFileSize})"",""(memberships.joinedAt,\\""{memberships,joinedAt}\\"")"",""(memberships.roles,\\""{memberships,roles}\\"")"",""(memberships.space,\\""{memberships,space}\\"")"",""(message,{message})"",""(mime,{mime})"",""(modelCard.aiEngine,\\""{modelCard,aiEngine}\\"")"",""(modelCard.aiEngine.additionalTechnicalDetails,\\""{modelCard,aiEngine,additionalTechnicalDetails}\\"")"",""(modelCard.aiEngine.areAnswersRestrictedToBodyOfKnowledge,\\""{modelCard,aiEngine,areAnswersRestrictedToBodyOfKnowledge}\\"")"",""(modelCard.aiEngine.canAccessWebWhenAnswering,\\""{modelCard,aiEngine,canAccessWebWhenAnswering}\\"")"",""(modelCard.aiEngine.capabilities,\\""{modelCard,aiEngine,capabilities}\\"")"",""(modelCard.aiEngine.displayName,\\""{modelCard,aiEngine,displayName}\\"")"",""(modelCard.aiEngine.enabled,\\""{modelCard,aiEngine,enabled}\\"")"",""(modelCard.aiEngine.hostingLocation,\\""{modelCard,aiEngine,hostingLocation}\\"")"",""(modelCard.aiEngine.isExternal,\\""{modelCard,aiEngine,isExternal}\\"")"",""(modelCard.aiEngine.isInteractionDataUsedForTraining,\\""{modelCard,aiEngine,isInteractionDataUsedForTraining}\\"")"",""(modelCard.aiEngine.isUsingOpenWeightsModel,\\""{modelCard,aiEngine,isUsingOpenWeightsModel}\\"")"",""(modelCard.aiEngine.name,\\""{modelCard,aiEngine,name}\\"")"",""(modelCard.attestation,\\""{modelCard,attestation}\\"")"",""(modelCard.attestation.claims,\\""{modelCard,attestation,claims}\\"")"",""(modelCard.attestation.expiresAt,\\""{modelCard,attestation,expiresAt}\\"")"",""(modelCard.attestation.format,\\""{modelCard,attestation,format}\\"")"",""(modelCard.attestation.id,\\""{modelCard,attestation,id}\\"")"",""(modelCard.attestation.issuedAt,\\""{modelCard,attestation,issuedAt}\\"")"",""(modelCard.attestation.issuer,\\""{modelCard,attestation,issuer}\\"")"",""(modelCard.attestation.issuerExternal,\\""{modelCard,attestation,issuerExternal}\\"")"",""(modelCard.attestation.kind,\\""{modelCard,attestation,kind}\\"")"",""(modelCard.attestation.parent,\\""{modelCard,attestation,parent}\\"")"",""(modelCard.attestation.payloadFile,\\""{modelCard,attestation,payloadFile}\\"")"",""(modelCard.attestation.payloadFile.createdAt,\\""{modelCard,attestation,payloadFile,createdAt}\\"")"",""(modelCard.attestation.payloadFile.id,\\""{modelCard,attestation,payloadFile,id}\\"")"",""(modelCard.attestation.payloadFile.mime,\\""{modelCard,attestation,payloadFile,mime}\\"")"",""(modelCard.attestation.payloadFile.name,\\""{modelCard,attestation,payloadFile,name}\\"")"",""(modelCard.attestation.payloadFile.folder,\\""{modelCard,attestation,payloadFile,folder}\\"")"",""(modelCard.attestation.payloadFile.size,\\""{modelCard,attestation,payloadFile,size}\\"")"",""(modelCard.attestation.payloadFile.uploadedBy,\\""{modelCard,attestation,payloadFile,uploadedBy}\\"")"",""(modelCard.attestation.payloadFile.url,\\""{modelCard,attestation,payloadFile,url}\\"")"",""(modelCard.attestation.status,\\""{modelCard,attestation,status}\\"")"",""(modelCard.attestation.subject,\\""{modelCard,attestation,subject}\\"")"",""(modelCard.attestation.subjectHash,\\""{modelCard,attestation,subjectHash}\\"")"",""(modelCard.attestation.verification,\\""{modelCard,attestation,verification}\\"")"",""(modelCard.attestation.verifiedAt,\\""{modelCard,attestation,verifiedAt}\\"")"",""(modelCard.monitoring,\\""{modelCard,monitoring}\\"")"",""(modelCard.monitoring.isUsageMonitoredByAlkemio,\\""{modelCard,monitoring,isUsageMonitoredByAlkemio}\\"")"",""(modelCard.spaceUsage,\\""{modelCard,spaceUsage}\\"")"",""(modelCard.spaceUsage.flags,\\""{modelCard,spaceUsage,flags}\\"")"",""(modelCard.spaceUsage.flags.enabled,\\""{modelCard,spaceUsage,flags,enabled}\\"")"",""(modelCard.spaceUsage.flags.name,\\""{modelCard,spaceUsage,flags,name}\\"")"",""(modelCard.spaceUsage.modelCardEntry,\\""{modelCard,spaceUsage,modelCardEntry}\\"")"",""(modelCardEntry,{modelCardEntry})"",""(monitoring,{monitoring})"",""(name,{name})"",""(namespace,{namespace})"",""(notificationPrefs,{notificationPrefs})"",""(owner,{owner})"",""(packs,{packs})"",""(parent,{parent})"",""(payloadFile,{payloadFile})"",""(pendingInvitations,{pendingInvitations})"",""(pendingInvitations.actor,\\""{pendingInvitations,actor}\\"")"",""(pendingInvitations.answers,\\""{pendingInvitations,answers}\\"")"",""(pendingInvitations.availableEvents,\\""{pendingInvitations,availableEvents}\\"")"",""(pendingInvitations.createdAt,\\""{pendingInvitations,createdAt}\\"")"",""(pendingInvitations.createdBy,\\""{pendingInvitations,createdBy}\\"")"",""(pendingInvitations.decidedAt,\\""{pendingInvitations,decidedAt}\\"")"",""(pendingInvitations.decidedBy,\\""{pendingInvitations,decidedBy}\\"")"",""(pendingInvitations.direction,\\""{pendingInvitations,direction}\\"")"",""(pendingInvitations.email,\\""{pendingInvitations,email}\\"")"",""(pendingInvitations.id,\\""{pendingInvitations,id}\\"")"",""(pendingInvitations.language,\\""{pendingInvitations,language}\\"")"",""(pendingInvitations.message,\\""{pendingInvitations,message}\\"")"",""(pendingInvitations.profileCreated,\\""{pendingInvitations,profileCreated}\\"")"",""(pendingInvitations.resource,\\""{pendingInvitations,resource}\\"")"",""(pendingInvitations.roles,\\""{pendingInvitations,roles}\\"")"",""(pendingInvitations.space,\\""{pendingInvitations,space}\\"")"",""(pendingInvitations.state,\\""{pendingInvitations,state}\\"")"",""(pendingInvitations.updatedAt,\\""{pendingInvitations,updatedAt}\\"")"",""(pendingInvitations.withheldRoles,\\""{pendingInvitations,withheldRoles}\\"")"",""(pendingInvitations.withheldRoles.reason,\\""{pendingInvitations,withheldRoles,reason}\\"")"",""(pendingInvitations.withheldRoles.role,\\""{pendingInvitations,withheldRoles,role}\\"")"",""(pendingInvitations.wouldJoin,\\""{pendingInvitations,wouldJoin}\\"")"",""(pendingInvitations.wouldJoin.displayName,\\""{pendingInvitations,wouldJoin,displayName}\\"")"",""(pendingInvitations.wouldJoin.url,\\""{pendingInvitations,wouldJoin,url}\\"")"",""(plan,{plan})"",""(planAssignments,{planAssignments})"",""(pricing,{pricing})"",""(privileges,{privileges})"",""(profileCreated,{profileCreated})"",""(quotaBytes,{quotaBytes})"",""(reason,{reason})"",""(folder,{folder})"",""(remaining,{remaining})"",""(requiresContact,{requiresContact})"",""(resource,{resource})"",""(role,{role})"",""(roles,{roles})"",""(scope,{scope})"",""(searchVisibility,{searchVisibility})"",""(settings,{settings})"",""(size,{size})"",""(sortOrder,{sortOrder})"",""(spaceUsage,{spaceUsage})"",""(spaces,{spaces})"",""(state,{state})"",""(status,{status})"",""(storage,{storage})"",""(subject,{subject})"",""(subjectHash,{subjectHash})"",""(tagline,{tagline})"",""(tier,{tier})"",""(title,{title})"",""(update,{update})"",""(updatedAt,{updatedAt})"",""(uploadedBy,{uploadedBy})"",""(uri,{uri})"",""(url,{url})"",""(usage,{usage})"",""(usedBytes,{usedBytes})"",""(value,{value})"",""(verification,{verification})"",""(verifiedAt,{verifiedAt})"",""(withheldRoles,{withheldRoles})"",""(wouldJoin,{wouldJoin})""}",{},"{""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='vc_platform_settings')::text||',{settings},\\""{Details,settings}\\"",setting)""}","{""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='capabilities')::text||',{capabilities},\\""{Details,actor,capabilities}\\"",choice_set)"",""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='keywords')::text||',{keywords},\\""{Details,actor,keywords}\\"",choice_set)"",""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='tags')::text||',{tags},{Tags},choice_set)""}",)')::public.authz_read_projection,'{"(,read,{READ},,{Actor})","(,update,{UPDATE},,{Actor})","(,delete,{DELETE},,{Actor})","(,message,{CREATE_MESSAGE},,\"{Actor,Agent}\")","(,invite,{INVITE},,{Actor})","(,readPII,{READ_USER_PII},,)"}','{"(account,READ)","(ancestors,READ_META)","(avatar,READ_META)","(closestReadable,READ_META)","(description,READ_META)","(displayName,READ_META)","(engine,READ)","(homepage,READ_META)","(keywords,READ)","(kind,READ_META)","(knowledge,READ)","(knowledgeContentsVisible,UPDATE)","(knowledgeDescription,READ)","(knowledgeKind,READ)","(links,READ)","(listed,READ)","(location,READ_META)","(memberships,READ_META)","(modelCard,READ)","(searchVisibility,READ)","(settings,READ)","(space,READ_META)","(tagline,READ_META)","(url,READ_META)","(promote,PLATFORM_PROMOTE_MANAGE)"}',NULL,'{promote}','{"(account,privilege,READ)","(ancestors,privilege,READ_META)","(closestReadable,privilege,READ)","(homepage,privilege,READ_META)","(knowledge,privilege,READ_META)","(memberships,privilege,READ_META)","(space,privilege,READ_META)"}','{}','{application/pdf,application/vnd.ms-excel,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet,application/vnd.oasis.opendocument.spreadsheet,text/csv,text/calendar,application/msword,application/vnd.openxmlformats-officedocument.wordprocessingml.document,application/vnd.oasis.opendocument.text,application/rtf,application/vnd.ms-powerpoint,application/vnd.openxmlformats-officedocument.presentationml.presentation,application/vnd.oasis.opendocument.presentation,application/vnd.ms-powerpoint.presentation.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.slideshow,application/vnd.ms-powerpoint.slideshow.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.template,application/vnd.ms-powerpoint.template.macroEnabled.12,application/vnd.oasis.opendocument.graphics,image/bmp,image/jpg,image/jpeg,image/x-png,image/png,image/gif,image/webp,image/svg+xml,image/avif,image/heic,image/heif}','{}','{}','kind','status',NULL,NULL),
 (NULL,'service_actor','true','false','true','agent',NULL,'true','agent','{"handle":"minted","parking":"not_supported","about_title":{"max":128,"min":3,"required":true},"agent_kinds":{"vc":{"model_card":{"monitoring":{"isUsageMonitoredByAlkemio":true},"spaceUsage":[{"flags":[{"name":"space-capability-tagging","enabled":true},{"name":"space-capability-create-content","enabled":false},{"name":"space-capability-community-management","enabled":false}],"modelCardEntry":"space-capabilities"},{"flags":[{"name":"space-data-access-about","enabled":true},{"name":"space-data-access-content","enabled":false},{"name":"space-data-access-subspaces","enabled":false}],"modelCardEntry":"space-data-access"},{"flags":[{"name":"space-role-member","enabled":true},{"name":"space-role-admin","enabled":false}],"modelCardEntry":"space-role-required"}]},"config_read":{"paths":["/model","/prompts","/prompt_graph","/external/assistant_id"],"privilege":"UPDATE","value_schema":{"type":"object","$defs":{"Edge":{"type":"object","properties":{"to":{"type":["string","null"]},"from":{"type":["string","null"]}},"additionalProperties":false},"Node":{"type":"object","required":["name","system"],"properties":{"name":{"type":"string"},"output":{"anyOf":[{"$ref":"#/$defs/DataStruct"},{"type":"null"}]},"prompt":{"type":["string","null"]},"system":{"type":"boolean"},"input_variables":{"type":["array","null"],"items":{"type":"string"}}},"additionalProperties":false},"DataPoint":{"type":"object","required":["name"],"properties":{"name":{"type":"string"},"type":{"type":["string","null"]},"items":{"anyOf":[{"$ref":"#/$defs/DataStruct"},{"type":"null"}]},"optional":{"type":["boolean","null"]},"description":{"type":["string","null"]}},"additionalProperties":false},"DataStruct":{"type":"object","properties":{"type":{"type":["string","null"]},"title":{"type":["string","null"]},"properties":{"type":["array","null"],"items":{"$ref":"#/$defs/DataPoint"}}},"additionalProperties":false}},"properties":{"model":{"type":["string","null"]},"prompts":{"type":["array","null"],"items":{"type":"string"}},"external":{"type":"object","properties":{"assistant_id":{"type":["string","null"]}},"additionalProperties":false},"prompt_graph":{"type":["object","null"],"properties":{"end":{"type":["string","null"]},"edges":{"type":["array","null"],"items":{"$ref":"#/$defs/Edge"}},"nodes":{"type":["array","null"],"items":{"$ref":"#/$defs/Node"}},"start":{"type":["string","null"]},"state":{"anyOf":[{"$ref":"#/$defs/DataStruct"},{"type":"null"}]}},"additionalProperties":false}},"additionalProperties":false}}},"bot":{},"service":{},"assistant":{}},"handle_rename_requires":null}','1',NULL,'{}','true',NULL,NULL,'{}','{"(assistant,\"{anonymous,registered}\")","(service,\"{anonymous,registered}\")","(bot,\"{anonymous,registered}\")"}',NULL,'{}',NULL,NULL,('("{""(Node,\\""{GenericActor,Node,Actor}\\"",{})"",""(Actor,\\""{GenericActor,Node,Actor}\\"",{})"",""(GenericActor,\\""{GenericActor,Node,Actor}\\"",{})""}","{""({about})"",""({can})""}","{""({node},Node)"",""({actor},Actor)""}","{""({ancestors},{ancestors},ancestors,Node,f)"",""({closestReadable},{closestReadable},closestReadable,Node,f)"",""({space},{space},space,Space,f)"",""({homepage},{homepage},homepage,Space,f)""}",{can},{},"{""(ID,\\""{\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)""}","(f,minted,f,{},{})","{""(closestReadable,{closestReadable})"",""(ancestors,{ancestors})"",""(space,{space})"",""(homepage,{homepage})"",""(about,{about})"",""(account,{account})"",""(account.canAcceptTransfer,\\""{account,canAcceptTransfer}\\"")"",""(account.canCreate,\\""{account,canCreate}\\"")"",""(account.canCreate.allowed,\\""{account,canCreate,allowed}\\"")"",""(account.canCreate.byEntitlement,\\""{account,canCreate,byEntitlement}\\"")"",""(account.canCreate.byEntitlement.allowed,\\""{account,canCreate,byEntitlement,allowed}\\"")"",""(account.canCreate.byEntitlement.name,\\""{account,canCreate,byEntitlement,name}\\"")"",""(account.canCreate.byEntitlement.reason,\\""{account,canCreate,byEntitlement,reason}\\"")"",""(account.canCreate.byEntitlement.remaining,\\""{account,canCreate,byEntitlement,remaining}\\"")"",""(account.canCreate.kind,\\""{account,canCreate,kind}\\"")"",""(account.canCreate.reason,\\""{account,canCreate,reason}\\"")"",""(account.entitlements,\\""{account,entitlements}\\"")"",""(account.entitlements.limit,\\""{account,entitlements,limit}\\"")"",""(account.entitlements.name,\\""{account,entitlements,name}\\"")"",""(account.entitlements.usage,\\""{account,entitlements,usage}\\"")"",""(account.externalSubscriptionLinked,\\""{account,externalSubscriptionLinked}\\"")"",""(account.host,\\""{account,host}\\"")"",""(account.hosted,\\""{account,hosted}\\"")"",""(account.hosted.agents,\\""{account,hosted,agents}\\"")"",""(account.hosted.homepages,\\""{account,hosted,homepages}\\"")"",""(account.hosted.packs,\\""{account,hosted,packs}\\"")"",""(account.hosted.spaces,\\""{account,hosted,spaces}\\"")"",""(account.id,\\""{account,id}\\"")"",""(account.planAssignments,\\""{account,planAssignments}\\"")"",""(account.planAssignments.assignedAt,\\""{account,planAssignments,assignedAt}\\"")"",""(account.planAssignments.expiresAt,\\""{account,planAssignments,expiresAt}\\"")"",""(account.planAssignments.externalRef,\\""{account,planAssignments,externalRef}\\"")"",""(account.planAssignments.id,\\""{account,planAssignments,id}\\"")"",""(account.planAssignments.plan,\\""{account,planAssignments,plan}\\"")"",""(account.planAssignments.plan.autoAssignTo,\\""{account,planAssignments,plan,autoAssignTo}\\"")"",""(account.planAssignments.plan.enabled,\\""{account,planAssignments,plan,enabled}\\"")"",""(account.planAssignments.plan.entitlements,\\""{account,planAssignments,plan,entitlements}\\"")"",""(account.planAssignments.plan.entitlements.limit,\\""{account,planAssignments,plan,entitlements,limit}\\"")"",""(account.planAssignments.plan.entitlements.name,\\""{account,planAssignments,plan,entitlements,name}\\"")"",""(account.planAssignments.plan.entitlements.usage,\\""{account,planAssignments,plan,entitlements,usage}\\"")"",""(account.planAssignments.plan.id,\\""{account,planAssignments,plan,id}\\"")"",""(account.planAssignments.plan.name,\\""{account,planAssignments,plan,name}\\"")"",""(account.planAssignments.plan.pricing,\\""{account,planAssignments,plan,pricing}\\"")"",""(account.planAssignments.plan.requiresContact,\\""{account,planAssignments,plan,requiresContact}\\"")"",""(account.planAssignments.plan.scope,\\""{account,planAssignments,plan,scope}\\"")"",""(account.planAssignments.plan.sortOrder,\\""{account,planAssignments,plan,sortOrder}\\"")"",""(account.planAssignments.plan.tier,\\""{account,planAssignments,plan,tier}\\"")"",""(account.storage,\\""{account,storage}\\"")"",""(account.storage.allowedMimeTypes,\\""{account,storage,allowedMimeTypes}\\"")"",""(account.storage.can,\\""{account,storage,can}\\"")"",""(account.storage.maxFileSize,\\""{account,storage,maxFileSize}\\"")"",""(account.storage.quotaBytes,\\""{account,storage,quotaBytes}\\"")"",""(account.storage.usedBytes,\\""{account,storage,usedBytes}\\"")"",""(actorType,{actorType})"",""(agents,{agents})"",""(allowed,{allowed})"",""(allowedMimeTypes,{allowedMimeTypes})"",""(alt,{alt})"",""(aspectRatio,{aspectRatio})"",""(assignedAt,{assignedAt})"",""(autoAssignTo,{autoAssignTo})"",""(avatar,{avatar})"",""(avatar.alt,\\""{avatar,alt}\\"")"",""(avatar.aspectRatio,\\""{avatar,aspectRatio}\\"")"",""(avatar.displayName,\\""{avatar,displayName}\\"")"",""(avatar.file,\\""{avatar,file}\\"")"",""(avatar.file.createdAt,\\""{avatar,file,createdAt}\\"")"",""(avatar.file.id,\\""{avatar,file,id}\\"")"",""(avatar.file.mime,\\""{avatar,file,mime}\\"")"",""(avatar.file.name,\\""{avatar,file,name}\\"")"",""(avatar.file.folder,\\""{avatar,file,folder}\\"")"",""(avatar.file.size,\\""{avatar,file,size}\\"")"",""(avatar.file.uploadedBy,\\""{avatar,file,uploadedBy}\\"")"",""(avatar.file.url,\\""{avatar,file,url}\\"")"",""(avatar.owner,\\""{avatar,owner}\\"")"",""(avatar.sortOrder,\\""{avatar,sortOrder}\\"")"",""(banner,{banner})"",""(banner.alt,\\""{banner,alt}\\"")"",""(banner.aspectRatio,\\""{banner,aspectRatio}\\"")"",""(banner.displayName,\\""{banner,displayName}\\"")"",""(banner.file,\\""{banner,file}\\"")"",""(banner.file.createdAt,\\""{banner,file,createdAt}\\"")"",""(banner.file.id,\\""{banner,file,id}\\"")"",""(banner.file.mime,\\""{banner,file,mime}\\"")"",""(banner.file.name,\\""{banner,file,name}\\"")"",""(banner.file.folder,\\""{banner,file,folder}\\"")"",""(banner.file.size,\\""{banner,file,size}\\"")"",""(banner.file.uploadedBy,\\""{banner,file,uploadedBy}\\"")"",""(banner.file.url,\\""{banner,file,url}\\"")"",""(banner.owner,\\""{banner,owner}\\"")"",""(banner.sortOrder,\\""{banner,sortOrder}\\"")"",""(byEntitlement,{byEntitlement})"",""(can,{can})"",""(canAcceptTransfer,{canAcceptTransfer})"",""(canCreate,{canCreate})"",""(card,{card})"",""(card.alt,\\""{card,alt}\\"")"",""(card.aspectRatio,\\""{card,aspectRatio}\\"")"",""(card.displayName,\\""{card,displayName}\\"")"",""(card.file,\\""{card,file}\\"")"",""(card.file.createdAt,\\""{card,file,createdAt}\\"")"",""(card.file.id,\\""{card,file,id}\\"")"",""(card.file.mime,\\""{card,file,mime}\\"")"",""(card.file.name,\\""{card,file,name}\\"")"",""(card.file.folder,\\""{card,file,folder}\\"")"",""(card.file.size,\\""{card,file,size}\\"")"",""(card.file.uploadedBy,\\""{card,file,uploadedBy}\\"")"",""(card.file.url,\\""{card,file,url}\\"")"",""(card.owner,\\""{card,owner}\\"")"",""(card.sortOrder,\\""{card,sortOrder}\\"")"",""(createdAt,{createdAt})"",""(delete,{delete})"",""(description,{description})"",""(displayName,{displayName})"",""(enabled,{enabled})"",""(entitlements,{entitlements})"",""(entityType,{entityType})"",""(expiresAt,{expiresAt})"",""(externalRef,{externalRef})"",""(externalSubscriptionLinked,{externalSubscriptionLinked})"",""(facets,{facets})"",""(facets.name,\\""{facets,name}\\"")"",""(facets.namespace,\\""{facets,namespace}\\"")"",""(facets.value,\\""{facets,value}\\"")"",""(file,{file})"",""(homepages,{homepages})"",""(host,{host})"",""(hosted,{hosted})"",""(id,{id})"",""(kind,{kind})"",""(limit,{limit})"",""(location,{location})"",""(maxFileSize,{maxFileSize})"",""(message,{message})"",""(mime,{mime})"",""(name,{name})"",""(namespace,{namespace})"",""(notificationPrefs,{notificationPrefs})"",""(owner,{owner})"",""(packs,{packs})"",""(plan,{plan})"",""(planAssignments,{planAssignments})"",""(pricing,{pricing})"",""(privileges,{privileges})"",""(quotaBytes,{quotaBytes})"",""(reason,{reason})"",""(folder,{folder})"",""(remaining,{remaining})"",""(requiresContact,{requiresContact})"",""(role,{role})"",""(scope,{scope})"",""(settings,{settings})"",""(size,{size})"",""(sortOrder,{sortOrder})"",""(spaces,{spaces})"",""(storage,{storage})"",""(tagline,{tagline})"",""(tier,{tier})"",""(update,{update})"",""(uploadedBy,{uploadedBy})"",""(url,{url})"",""(usage,{usage})"",""(usedBytes,{usedBytes})"",""(value,{value})""}",{},{},"{""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='tags')::text||',{tags},{Tags},choice_set)""}",)')::public.authz_read_projection,'{"(,read,{READ},,)","(,update,{UPDATE},,)","(,delete,{DELETE},,)","(,message,{CREATE_MESSAGE},,)","(,invite,{INVITE},,)","(,readPII,{READ_USER_PII},,)"}','{"(ancestors,READ_META)","(closestReadable,READ_META)","(homepage,READ_META)","(space,READ_META)"}',NULL,NULL,'{"(ancestors,privilege,READ_META)","(closestReadable,privilege,READ)","(homepage,privilege,READ_META)","(space,privilege,READ_META)"}','{}','{}','{search,directory,members,mentions}','{}','kind','status',NULL,NULL),
 (NULL,'guest','true','false','true','guest',NULL,'false',NULL,'{"handle":"none"}','0','{anonymous}','{}','true',NULL,NULL,'{}','{}',NULL,'{}',NULL,NULL,('("{""(Node,\\""{GenericActor,Node,Actor}\\"",{})"",""(Actor,\\""{GenericActor,Node,Actor}\\"",{})"",""(GenericActor,\\""{GenericActor,Node,Actor}\\"",{})""}","{""({about})"",""({can})""}","{""({node},Node)"",""({actor},Actor)""}","{""({ancestors},{ancestors},ancestors,Node,f)"",""({closestReadable},{closestReadable},closestReadable,Node,f)"",""({space},{space},space,Space,f)"",""({homepage},{homepage},homepage,Space,f)""}",{can},{},"{""(ID,\\""{\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)""}","(f,none,f,{},{})","{""(closestReadable,{closestReadable})"",""(ancestors,{ancestors})"",""(space,{space})"",""(homepage,{homepage})"",""(about,{about})"",""(account,{account})"",""(account.canAcceptTransfer,\\""{account,canAcceptTransfer}\\"")"",""(account.canCreate,\\""{account,canCreate}\\"")"",""(account.canCreate.allowed,\\""{account,canCreate,allowed}\\"")"",""(account.canCreate.byEntitlement,\\""{account,canCreate,byEntitlement}\\"")"",""(account.canCreate.byEntitlement.allowed,\\""{account,canCreate,byEntitlement,allowed}\\"")"",""(account.canCreate.byEntitlement.name,\\""{account,canCreate,byEntitlement,name}\\"")"",""(account.canCreate.byEntitlement.reason,\\""{account,canCreate,byEntitlement,reason}\\"")"",""(account.canCreate.byEntitlement.remaining,\\""{account,canCreate,byEntitlement,remaining}\\"")"",""(account.canCreate.kind,\\""{account,canCreate,kind}\\"")"",""(account.canCreate.reason,\\""{account,canCreate,reason}\\"")"",""(account.entitlements,\\""{account,entitlements}\\"")"",""(account.entitlements.limit,\\""{account,entitlements,limit}\\"")"",""(account.entitlements.name,\\""{account,entitlements,name}\\"")"",""(account.entitlements.usage,\\""{account,entitlements,usage}\\"")"",""(account.externalSubscriptionLinked,\\""{account,externalSubscriptionLinked}\\"")"",""(account.host,\\""{account,host}\\"")"",""(account.hosted,\\""{account,hosted}\\"")"",""(account.hosted.agents,\\""{account,hosted,agents}\\"")"",""(account.hosted.homepages,\\""{account,hosted,homepages}\\"")"",""(account.hosted.packs,\\""{account,hosted,packs}\\"")"",""(account.hosted.spaces,\\""{account,hosted,spaces}\\"")"",""(account.id,\\""{account,id}\\"")"",""(account.planAssignments,\\""{account,planAssignments}\\"")"",""(account.planAssignments.assignedAt,\\""{account,planAssignments,assignedAt}\\"")"",""(account.planAssignments.expiresAt,\\""{account,planAssignments,expiresAt}\\"")"",""(account.planAssignments.externalRef,\\""{account,planAssignments,externalRef}\\"")"",""(account.planAssignments.id,\\""{account,planAssignments,id}\\"")"",""(account.planAssignments.plan,\\""{account,planAssignments,plan}\\"")"",""(account.planAssignments.plan.autoAssignTo,\\""{account,planAssignments,plan,autoAssignTo}\\"")"",""(account.planAssignments.plan.enabled,\\""{account,planAssignments,plan,enabled}\\"")"",""(account.planAssignments.plan.entitlements,\\""{account,planAssignments,plan,entitlements}\\"")"",""(account.planAssignments.plan.entitlements.limit,\\""{account,planAssignments,plan,entitlements,limit}\\"")"",""(account.planAssignments.plan.entitlements.name,\\""{account,planAssignments,plan,entitlements,name}\\"")"",""(account.planAssignments.plan.entitlements.usage,\\""{account,planAssignments,plan,entitlements,usage}\\"")"",""(account.planAssignments.plan.id,\\""{account,planAssignments,plan,id}\\"")"",""(account.planAssignments.plan.name,\\""{account,planAssignments,plan,name}\\"")"",""(account.planAssignments.plan.pricing,\\""{account,planAssignments,plan,pricing}\\"")"",""(account.planAssignments.plan.requiresContact,\\""{account,planAssignments,plan,requiresContact}\\"")"",""(account.planAssignments.plan.scope,\\""{account,planAssignments,plan,scope}\\"")"",""(account.planAssignments.plan.sortOrder,\\""{account,planAssignments,plan,sortOrder}\\"")"",""(account.planAssignments.plan.tier,\\""{account,planAssignments,plan,tier}\\"")"",""(account.storage,\\""{account,storage}\\"")"",""(account.storage.allowedMimeTypes,\\""{account,storage,allowedMimeTypes}\\"")"",""(account.storage.can,\\""{account,storage,can}\\"")"",""(account.storage.maxFileSize,\\""{account,storage,maxFileSize}\\"")"",""(account.storage.quotaBytes,\\""{account,storage,quotaBytes}\\"")"",""(account.storage.usedBytes,\\""{account,storage,usedBytes}\\"")"",""(actorType,{actorType})"",""(agents,{agents})"",""(allowed,{allowed})"",""(allowedMimeTypes,{allowedMimeTypes})"",""(alt,{alt})"",""(aspectRatio,{aspectRatio})"",""(assignedAt,{assignedAt})"",""(autoAssignTo,{autoAssignTo})"",""(avatar,{avatar})"",""(avatar.alt,\\""{avatar,alt}\\"")"",""(avatar.aspectRatio,\\""{avatar,aspectRatio}\\"")"",""(avatar.displayName,\\""{avatar,displayName}\\"")"",""(avatar.file,\\""{avatar,file}\\"")"",""(avatar.file.createdAt,\\""{avatar,file,createdAt}\\"")"",""(avatar.file.id,\\""{avatar,file,id}\\"")"",""(avatar.file.mime,\\""{avatar,file,mime}\\"")"",""(avatar.file.name,\\""{avatar,file,name}\\"")"",""(avatar.file.folder,\\""{avatar,file,folder}\\"")"",""(avatar.file.size,\\""{avatar,file,size}\\"")"",""(avatar.file.uploadedBy,\\""{avatar,file,uploadedBy}\\"")"",""(avatar.file.url,\\""{avatar,file,url}\\"")"",""(avatar.owner,\\""{avatar,owner}\\"")"",""(avatar.sortOrder,\\""{avatar,sortOrder}\\"")"",""(banner,{banner})"",""(banner.alt,\\""{banner,alt}\\"")"",""(banner.aspectRatio,\\""{banner,aspectRatio}\\"")"",""(banner.displayName,\\""{banner,displayName}\\"")"",""(banner.file,\\""{banner,file}\\"")"",""(banner.file.createdAt,\\""{banner,file,createdAt}\\"")"",""(banner.file.id,\\""{banner,file,id}\\"")"",""(banner.file.mime,\\""{banner,file,mime}\\"")"",""(banner.file.name,\\""{banner,file,name}\\"")"",""(banner.file.folder,\\""{banner,file,folder}\\"")"",""(banner.file.size,\\""{banner,file,size}\\"")"",""(banner.file.uploadedBy,\\""{banner,file,uploadedBy}\\"")"",""(banner.file.url,\\""{banner,file,url}\\"")"",""(banner.owner,\\""{banner,owner}\\"")"",""(banner.sortOrder,\\""{banner,sortOrder}\\"")"",""(byEntitlement,{byEntitlement})"",""(can,{can})"",""(canAcceptTransfer,{canAcceptTransfer})"",""(canCreate,{canCreate})"",""(card,{card})"",""(card.alt,\\""{card,alt}\\"")"",""(card.aspectRatio,\\""{card,aspectRatio}\\"")"",""(card.displayName,\\""{card,displayName}\\"")"",""(card.file,\\""{card,file}\\"")"",""(card.file.createdAt,\\""{card,file,createdAt}\\"")"",""(card.file.id,\\""{card,file,id}\\"")"",""(card.file.mime,\\""{card,file,mime}\\"")"",""(card.file.name,\\""{card,file,name}\\"")"",""(card.file.folder,\\""{card,file,folder}\\"")"",""(card.file.size,\\""{card,file,size}\\"")"",""(card.file.uploadedBy,\\""{card,file,uploadedBy}\\"")"",""(card.file.url,\\""{card,file,url}\\"")"",""(card.owner,\\""{card,owner}\\"")"",""(card.sortOrder,\\""{card,sortOrder}\\"")"",""(createdAt,{createdAt})"",""(delete,{delete})"",""(description,{description})"",""(displayName,{displayName})"",""(enabled,{enabled})"",""(entitlements,{entitlements})"",""(entityType,{entityType})"",""(expiresAt,{expiresAt})"",""(externalRef,{externalRef})"",""(externalSubscriptionLinked,{externalSubscriptionLinked})"",""(facets,{facets})"",""(facets.name,\\""{facets,name}\\"")"",""(facets.namespace,\\""{facets,namespace}\\"")"",""(facets.value,\\""{facets,value}\\"")"",""(file,{file})"",""(homepages,{homepages})"",""(host,{host})"",""(hosted,{hosted})"",""(id,{id})"",""(kind,{kind})"",""(limit,{limit})"",""(location,{location})"",""(maxFileSize,{maxFileSize})"",""(message,{message})"",""(mime,{mime})"",""(name,{name})"",""(namespace,{namespace})"",""(notificationPrefs,{notificationPrefs})"",""(owner,{owner})"",""(packs,{packs})"",""(plan,{plan})"",""(planAssignments,{planAssignments})"",""(pricing,{pricing})"",""(privileges,{privileges})"",""(quotaBytes,{quotaBytes})"",""(reason,{reason})"",""(folder,{folder})"",""(remaining,{remaining})"",""(requiresContact,{requiresContact})"",""(role,{role})"",""(scope,{scope})"",""(settings,{settings})"",""(size,{size})"",""(sortOrder,{sortOrder})"",""(spaces,{spaces})"",""(storage,{storage})"",""(tagline,{tagline})"",""(tier,{tier})"",""(update,{update})"",""(uploadedBy,{uploadedBy})"",""(url,{url})"",""(usage,{usage})"",""(usedBytes,{usedBytes})"",""(value,{value})""}",{},{},"{""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='tags')::text||',{tags},{Tags},choice_set)""}",)')::public.authz_read_projection,'{"(,read,{READ},,)","(,update,{UPDATE},,)","(,delete,{DELETE},,)","(,message,{CREATE_MESSAGE},,)","(,invite,{INVITE},,)","(,readPII,{READ_USER_PII},,)"}','{"(ancestors,READ_META)","(closestReadable,READ_META)","(homepage,READ_META)","(space,READ_META)"}',NULL,NULL,'{"(ancestors,privilege,READ_META)","(closestReadable,privilege,READ)","(homepage,privilege,READ_META)","(space,privilege,READ_META)"}','{}','{}','{search,directory,members}','{}',NULL,NULL,NULL,NULL),
 (NULL,'parked_actor','true','false','false','parked_actor',NULL,'false','parked_actor','{"face":{"user":"Deleted user","guest":"Deleted user","organization":"Deleted organization","account":"Deleted account","virtual_contributor":"Deleted virtual contributor"},"modes":{"user":["scrub","kept"],"guest":["kept"],"organization":["scrub"],"account":["scrub","kept"],"virtual_contributor":["scrub","kept"]},"handle":"none","search":"none","parking":"not_supported","authority":{"user":{"scrub":"PARK_ACTOR_SCRUB","admin":"PLATFORM_USERS_ADMIN"},"guest":{"scrub":"PARK_ACTOR_SCRUB","admin":"PLATFORM_USERS_ADMIN"},"organization":{"scrub":"PARK_ACTOR_SCRUB","admin":"PLATFORM_USERS_ADMIN"},"account":{"scrub":"DELETE","admin":"PLATFORM_CONTENT_FULL_ACCESS"},"virtual_contributor":{"scrub":"DELETE","admin":"PLATFORM_CONTENT_FULL_ACCESS"}},"parked_from":["user","guest","organization","account","virtual_contributor"],"profile_url":"not_found","proof_pairs":[{"reason":"capture","source":"identities","executor":"service","operation":"STATE_INACTIVE","reference":"capture","transition":"kept"},{"reason":"capture","source":"identities","executor":"service","operation":"STATE_ACTIVE","reference":"capture","transition":"restore"},{"reason":"capture","source":"identity_credentials","executor":"service","operation":"STATE_INACTIVE","reference":"capture","transition":"kept"},{"reason":"capture","source":"identity_credentials","executor":"service","operation":"STATE_ACTIVE","reference":"capture","transition":"restore"},{"reason":"capture","source":"identity_verifiable_addresses","executor":"service","operation":"STATE_INACTIVE","reference":"capture","transition":"kept"},{"reason":"capture","source":"identity_verifiable_addresses","executor":"service","operation":"STATE_ACTIVE","reference":"capture","transition":"restore"},{"source":"intent","executor":"intent","operation":"PARK_SCRUB","reference":"none","transition":"scrub"},{"source":"intent","executor":"intent","operation":"PARK_KEPT","reference":"none","transition":"kept"},{"source":"intent","executor":"intent","operation":"RESTORE","reference":"none","transition":"restore"},{"reason":"guest_merge","source":"core","executor":"service","operation":"GUEST_MERGE","reference":"none","transition":"kept","parked_from":["guest"]},{"reason":"guest_sweep","source":"core","executor":"service","operation":"GUEST_SWEEP","reference":"none","transition":"kept","parked_from":["guest"]}],"restores_to":["user","organization"],"identity_state":{"kept":"inactive","scrub":"deleted","restore":"active"},"restore_privilege":"PLATFORM_USERS_ADMIN","restore_memberships":false,"retained_visibility":"never"}','0','{}','{}','false',NULL,NULL,'{}','{}','{READ_META}','{}',NULL,NULL,('("{""(Node,\\""{GenericActor,Node,Actor}\\"",\\""{\\""\\""(user,\\\\\\\\\\""\\""{User,Node,Actor}\\\\\\\\\\""\\"")\\""\\"",\\""\\""(guest,\\\\\\\\\\""\\""{User,Node,Actor}\\\\\\\\\\""\\"")\\""\\"",\\""\\""(organization,\\\\\\\\\\""\\""{Organization,Node,Actor}\\\\\\\\\\""\\"")\\""\\""}\\"")"",""(Actor,\\""{GenericActor,Node,Actor}\\"",\\""{\\""\\""(user,\\\\\\\\\\""\\""{User,Node,Actor}\\\\\\\\\\""\\"")\\""\\"",\\""\\""(guest,\\\\\\\\\\""\\""{User,Node,Actor}\\\\\\\\\\""\\"")\\""\\"",\\""\\""(organization,\\\\\\\\\\""\\""{Organization,Node,Actor}\\\\\\\\\\""\\"")\\""\\""}\\"")""}","{""({about})"",""({can})""}","{""({node},Node)"",""({actor},Actor)""}","{""({ancestors},{ancestors},ancestors,Node,f)"",""({closestReadable},{closestReadable},closestReadable,Node,f)"",""({space},{space},space,Space,f)"",""({homepage},{homepage},homepage,Space,f)""}",{can},{},"{""(ID,\\""{\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)""}","(f,none,t,""{user,guest,organization,account,virtual_contributor}"",""{""""Deleted user"""",""""Deleted user"""",""""Deleted organization"""",""""Deleted account"""",""""Deleted virtual contributor""""}"")","{""(closestReadable,{closestReadable})"",""(ancestors,{ancestors})"",""(space,{space})"",""(homepage,{homepage})"",""(about,{about})"",""(account,{account})"",""(account.canAcceptTransfer,\\""{account,canAcceptTransfer}\\"")"",""(account.canCreate,\\""{account,canCreate}\\"")"",""(account.canCreate.allowed,\\""{account,canCreate,allowed}\\"")"",""(account.canCreate.byEntitlement,\\""{account,canCreate,byEntitlement}\\"")"",""(account.canCreate.byEntitlement.allowed,\\""{account,canCreate,byEntitlement,allowed}\\"")"",""(account.canCreate.byEntitlement.name,\\""{account,canCreate,byEntitlement,name}\\"")"",""(account.canCreate.byEntitlement.reason,\\""{account,canCreate,byEntitlement,reason}\\"")"",""(account.canCreate.byEntitlement.remaining,\\""{account,canCreate,byEntitlement,remaining}\\"")"",""(account.canCreate.kind,\\""{account,canCreate,kind}\\"")"",""(account.canCreate.reason,\\""{account,canCreate,reason}\\"")"",""(account.entitlements,\\""{account,entitlements}\\"")"",""(account.entitlements.limit,\\""{account,entitlements,limit}\\"")"",""(account.entitlements.name,\\""{account,entitlements,name}\\"")"",""(account.entitlements.usage,\\""{account,entitlements,usage}\\"")"",""(account.externalSubscriptionLinked,\\""{account,externalSubscriptionLinked}\\"")"",""(account.host,\\""{account,host}\\"")"",""(account.hosted,\\""{account,hosted}\\"")"",""(account.hosted.agents,\\""{account,hosted,agents}\\"")"",""(account.hosted.homepages,\\""{account,hosted,homepages}\\"")"",""(account.hosted.packs,\\""{account,hosted,packs}\\"")"",""(account.hosted.spaces,\\""{account,hosted,spaces}\\"")"",""(account.id,\\""{account,id}\\"")"",""(account.planAssignments,\\""{account,planAssignments}\\"")"",""(account.planAssignments.assignedAt,\\""{account,planAssignments,assignedAt}\\"")"",""(account.planAssignments.expiresAt,\\""{account,planAssignments,expiresAt}\\"")"",""(account.planAssignments.externalRef,\\""{account,planAssignments,externalRef}\\"")"",""(account.planAssignments.id,\\""{account,planAssignments,id}\\"")"",""(account.planAssignments.plan,\\""{account,planAssignments,plan}\\"")"",""(account.planAssignments.plan.autoAssignTo,\\""{account,planAssignments,plan,autoAssignTo}\\"")"",""(account.planAssignments.plan.enabled,\\""{account,planAssignments,plan,enabled}\\"")"",""(account.planAssignments.plan.entitlements,\\""{account,planAssignments,plan,entitlements}\\"")"",""(account.planAssignments.plan.entitlements.limit,\\""{account,planAssignments,plan,entitlements,limit}\\"")"",""(account.planAssignments.plan.entitlements.name,\\""{account,planAssignments,plan,entitlements,name}\\"")"",""(account.planAssignments.plan.entitlements.usage,\\""{account,planAssignments,plan,entitlements,usage}\\"")"",""(account.planAssignments.plan.id,\\""{account,planAssignments,plan,id}\\"")"",""(account.planAssignments.plan.name,\\""{account,planAssignments,plan,name}\\"")"",""(account.planAssignments.plan.pricing,\\""{account,planAssignments,plan,pricing}\\"")"",""(account.planAssignments.plan.requiresContact,\\""{account,planAssignments,plan,requiresContact}\\"")"",""(account.planAssignments.plan.scope,\\""{account,planAssignments,plan,scope}\\"")"",""(account.planAssignments.plan.sortOrder,\\""{account,planAssignments,plan,sortOrder}\\"")"",""(account.planAssignments.plan.tier,\\""{account,planAssignments,plan,tier}\\"")"",""(account.storage,\\""{account,storage}\\"")"",""(account.storage.allowedMimeTypes,\\""{account,storage,allowedMimeTypes}\\"")"",""(account.storage.can,\\""{account,storage,can}\\"")"",""(account.storage.maxFileSize,\\""{account,storage,maxFileSize}\\"")"",""(account.storage.quotaBytes,\\""{account,storage,quotaBytes}\\"")"",""(account.storage.usedBytes,\\""{account,storage,usedBytes}\\"")"",""(actorType,{actorType})"",""(agents,{agents})"",""(allowed,{allowed})"",""(allowedMimeTypes,{allowedMimeTypes})"",""(alt,{alt})"",""(aspectRatio,{aspectRatio})"",""(assignedAt,{assignedAt})"",""(autoAssignTo,{autoAssignTo})"",""(avatar,{avatar})"",""(avatar.alt,\\""{avatar,alt}\\"")"",""(avatar.aspectRatio,\\""{avatar,aspectRatio}\\"")"",""(avatar.displayName,\\""{avatar,displayName}\\"")"",""(avatar.file,\\""{avatar,file}\\"")"",""(avatar.file.createdAt,\\""{avatar,file,createdAt}\\"")"",""(avatar.file.id,\\""{avatar,file,id}\\"")"",""(avatar.file.mime,\\""{avatar,file,mime}\\"")"",""(avatar.file.name,\\""{avatar,file,name}\\"")"",""(avatar.file.folder,\\""{avatar,file,folder}\\"")"",""(avatar.file.size,\\""{avatar,file,size}\\"")"",""(avatar.file.uploadedBy,\\""{avatar,file,uploadedBy}\\"")"",""(avatar.file.url,\\""{avatar,file,url}\\"")"",""(avatar.owner,\\""{avatar,owner}\\"")"",""(avatar.sortOrder,\\""{avatar,sortOrder}\\"")"",""(banner,{banner})"",""(banner.alt,\\""{banner,alt}\\"")"",""(banner.aspectRatio,\\""{banner,aspectRatio}\\"")"",""(banner.displayName,\\""{banner,displayName}\\"")"",""(banner.file,\\""{banner,file}\\"")"",""(banner.file.createdAt,\\""{banner,file,createdAt}\\"")"",""(banner.file.id,\\""{banner,file,id}\\"")"",""(banner.file.mime,\\""{banner,file,mime}\\"")"",""(banner.file.name,\\""{banner,file,name}\\"")"",""(banner.file.folder,\\""{banner,file,folder}\\"")"",""(banner.file.size,\\""{banner,file,size}\\"")"",""(banner.file.uploadedBy,\\""{banner,file,uploadedBy}\\"")"",""(banner.file.url,\\""{banner,file,url}\\"")"",""(banner.owner,\\""{banner,owner}\\"")"",""(banner.sortOrder,\\""{banner,sortOrder}\\"")"",""(byEntitlement,{byEntitlement})"",""(can,{can})"",""(canAcceptTransfer,{canAcceptTransfer})"",""(canCreate,{canCreate})"",""(card,{card})"",""(card.alt,\\""{card,alt}\\"")"",""(card.aspectRatio,\\""{card,aspectRatio}\\"")"",""(card.displayName,\\""{card,displayName}\\"")"",""(card.file,\\""{card,file}\\"")"",""(card.file.createdAt,\\""{card,file,createdAt}\\"")"",""(card.file.id,\\""{card,file,id}\\"")"",""(card.file.mime,\\""{card,file,mime}\\"")"",""(card.file.name,\\""{card,file,name}\\"")"",""(card.file.folder,\\""{card,file,folder}\\"")"",""(card.file.size,\\""{card,file,size}\\"")"",""(card.file.uploadedBy,\\""{card,file,uploadedBy}\\"")"",""(card.file.url,\\""{card,file,url}\\"")"",""(card.owner,\\""{card,owner}\\"")"",""(card.sortOrder,\\""{card,sortOrder}\\"")"",""(createdAt,{createdAt})"",""(delete,{delete})"",""(description,{description})"",""(displayName,{displayName})"",""(enabled,{enabled})"",""(entitlements,{entitlements})"",""(entityType,{entityType})"",""(expiresAt,{expiresAt})"",""(externalRef,{externalRef})"",""(externalSubscriptionLinked,{externalSubscriptionLinked})"",""(facets,{facets})"",""(facets.name,\\""{facets,name}\\"")"",""(facets.namespace,\\""{facets,namespace}\\"")"",""(facets.value,\\""{facets,value}\\"")"",""(file,{file})"",""(homepages,{homepages})"",""(host,{host})"",""(hosted,{hosted})"",""(id,{id})"",""(kind,{kind})"",""(limit,{limit})"",""(location,{location})"",""(maxFileSize,{maxFileSize})"",""(message,{message})"",""(mime,{mime})"",""(name,{name})"",""(namespace,{namespace})"",""(notificationPrefs,{notificationPrefs})"",""(owner,{owner})"",""(packs,{packs})"",""(plan,{plan})"",""(planAssignments,{planAssignments})"",""(pricing,{pricing})"",""(privileges,{privileges})"",""(quotaBytes,{quotaBytes})"",""(reason,{reason})"",""(folder,{folder})"",""(remaining,{remaining})"",""(requiresContact,{requiresContact})"",""(role,{role})"",""(scope,{scope})"",""(settings,{settings})"",""(size,{size})"",""(sortOrder,{sortOrder})"",""(spaces,{spaces})"",""(storage,{storage})"",""(tagline,{tagline})"",""(tier,{tier})"",""(update,{update})"",""(uploadedBy,{uploadedBy})"",""(url,{url})"",""(usage,{usage})"",""(usedBytes,{usedBytes})"",""(value,{value})""}",{},{},"{""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='tags')::text||',{tags},{Tags},choice_set)""}",)')::public.authz_read_projection,'{"(,read,{READ},,)","(,update,{UPDATE},,)","(,delete,{DELETE},,)","(,message,{CREATE_MESSAGE},,)","(,invite,{INVITE},,)","(,readPII,{READ_USER_PII},,)"}','{"(ancestors,READ_META)","(closestReadable,READ_META)","(homepage,READ_META)","(space,READ_META)"}',NULL,NULL,'{"(ancestors,privilege,READ_META)","(closestReadable,privilege,READ)","(homepage,privilege,READ_META)","(space,privilege,READ_META)"}','{}','{}','{search,directory,members,mentions}','{}',NULL,'status',NULL,NULL),
 (NULL,'anonymous','true','false','true',NULL,NULL,'false',NULL,'{"handle":"none","parking":"not_supported"}','0','{anonymous}','{}','false',NULL,NULL,'{}','{}',NULL,'{}',NULL,NULL,('("{""(Node,\\""{GenericActor,Node,Actor}\\"",{})"",""(Actor,\\""{GenericActor,Node,Actor}\\"",{})"",""(GenericActor,\\""{GenericActor,Node,Actor}\\"",{})""}","{""({about})"",""({can})""}","{""({node},Node)"",""({actor},Actor)""}","{""({ancestors},{ancestors},ancestors,Node,f)"",""({closestReadable},{closestReadable},closestReadable,Node,f)"",""({space},{space},space,Space,f)"",""({homepage},{homepage},homepage,Space,f)""}",{can},{},"{""(ID,\\""{\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)""}","(f,none,f,{},{})","{""(closestReadable,{closestReadable})"",""(ancestors,{ancestors})"",""(space,{space})"",""(homepage,{homepage})"",""(about,{about})"",""(account,{account})"",""(account.canAcceptTransfer,\\""{account,canAcceptTransfer}\\"")"",""(account.canCreate,\\""{account,canCreate}\\"")"",""(account.canCreate.allowed,\\""{account,canCreate,allowed}\\"")"",""(account.canCreate.byEntitlement,\\""{account,canCreate,byEntitlement}\\"")"",""(account.canCreate.byEntitlement.allowed,\\""{account,canCreate,byEntitlement,allowed}\\"")"",""(account.canCreate.byEntitlement.name,\\""{account,canCreate,byEntitlement,name}\\"")"",""(account.canCreate.byEntitlement.reason,\\""{account,canCreate,byEntitlement,reason}\\"")"",""(account.canCreate.byEntitlement.remaining,\\""{account,canCreate,byEntitlement,remaining}\\"")"",""(account.canCreate.kind,\\""{account,canCreate,kind}\\"")"",""(account.canCreate.reason,\\""{account,canCreate,reason}\\"")"",""(account.entitlements,\\""{account,entitlements}\\"")"",""(account.entitlements.limit,\\""{account,entitlements,limit}\\"")"",""(account.entitlements.name,\\""{account,entitlements,name}\\"")"",""(account.entitlements.usage,\\""{account,entitlements,usage}\\"")"",""(account.externalSubscriptionLinked,\\""{account,externalSubscriptionLinked}\\"")"",""(account.host,\\""{account,host}\\"")"",""(account.hosted,\\""{account,hosted}\\"")"",""(account.hosted.agents,\\""{account,hosted,agents}\\"")"",""(account.hosted.homepages,\\""{account,hosted,homepages}\\"")"",""(account.hosted.packs,\\""{account,hosted,packs}\\"")"",""(account.hosted.spaces,\\""{account,hosted,spaces}\\"")"",""(account.id,\\""{account,id}\\"")"",""(account.planAssignments,\\""{account,planAssignments}\\"")"",""(account.planAssignments.assignedAt,\\""{account,planAssignments,assignedAt}\\"")"",""(account.planAssignments.expiresAt,\\""{account,planAssignments,expiresAt}\\"")"",""(account.planAssignments.externalRef,\\""{account,planAssignments,externalRef}\\"")"",""(account.planAssignments.id,\\""{account,planAssignments,id}\\"")"",""(account.planAssignments.plan,\\""{account,planAssignments,plan}\\"")"",""(account.planAssignments.plan.autoAssignTo,\\""{account,planAssignments,plan,autoAssignTo}\\"")"",""(account.planAssignments.plan.enabled,\\""{account,planAssignments,plan,enabled}\\"")"",""(account.planAssignments.plan.entitlements,\\""{account,planAssignments,plan,entitlements}\\"")"",""(account.planAssignments.plan.entitlements.limit,\\""{account,planAssignments,plan,entitlements,limit}\\"")"",""(account.planAssignments.plan.entitlements.name,\\""{account,planAssignments,plan,entitlements,name}\\"")"",""(account.planAssignments.plan.entitlements.usage,\\""{account,planAssignments,plan,entitlements,usage}\\"")"",""(account.planAssignments.plan.id,\\""{account,planAssignments,plan,id}\\"")"",""(account.planAssignments.plan.name,\\""{account,planAssignments,plan,name}\\"")"",""(account.planAssignments.plan.pricing,\\""{account,planAssignments,plan,pricing}\\"")"",""(account.planAssignments.plan.requiresContact,\\""{account,planAssignments,plan,requiresContact}\\"")"",""(account.planAssignments.plan.scope,\\""{account,planAssignments,plan,scope}\\"")"",""(account.planAssignments.plan.sortOrder,\\""{account,planAssignments,plan,sortOrder}\\"")"",""(account.planAssignments.plan.tier,\\""{account,planAssignments,plan,tier}\\"")"",""(account.storage,\\""{account,storage}\\"")"",""(account.storage.allowedMimeTypes,\\""{account,storage,allowedMimeTypes}\\"")"",""(account.storage.can,\\""{account,storage,can}\\"")"",""(account.storage.maxFileSize,\\""{account,storage,maxFileSize}\\"")"",""(account.storage.quotaBytes,\\""{account,storage,quotaBytes}\\"")"",""(account.storage.usedBytes,\\""{account,storage,usedBytes}\\"")"",""(actorType,{actorType})"",""(agents,{agents})"",""(allowed,{allowed})"",""(allowedMimeTypes,{allowedMimeTypes})"",""(alt,{alt})"",""(aspectRatio,{aspectRatio})"",""(assignedAt,{assignedAt})"",""(autoAssignTo,{autoAssignTo})"",""(avatar,{avatar})"",""(avatar.alt,\\""{avatar,alt}\\"")"",""(avatar.aspectRatio,\\""{avatar,aspectRatio}\\"")"",""(avatar.displayName,\\""{avatar,displayName}\\"")"",""(avatar.file,\\""{avatar,file}\\"")"",""(avatar.file.createdAt,\\""{avatar,file,createdAt}\\"")"",""(avatar.file.id,\\""{avatar,file,id}\\"")"",""(avatar.file.mime,\\""{avatar,file,mime}\\"")"",""(avatar.file.name,\\""{avatar,file,name}\\"")"",""(avatar.file.folder,\\""{avatar,file,folder}\\"")"",""(avatar.file.size,\\""{avatar,file,size}\\"")"",""(avatar.file.uploadedBy,\\""{avatar,file,uploadedBy}\\"")"",""(avatar.file.url,\\""{avatar,file,url}\\"")"",""(avatar.owner,\\""{avatar,owner}\\"")"",""(avatar.sortOrder,\\""{avatar,sortOrder}\\"")"",""(banner,{banner})"",""(banner.alt,\\""{banner,alt}\\"")"",""(banner.aspectRatio,\\""{banner,aspectRatio}\\"")"",""(banner.displayName,\\""{banner,displayName}\\"")"",""(banner.file,\\""{banner,file}\\"")"",""(banner.file.createdAt,\\""{banner,file,createdAt}\\"")"",""(banner.file.id,\\""{banner,file,id}\\"")"",""(banner.file.mime,\\""{banner,file,mime}\\"")"",""(banner.file.name,\\""{banner,file,name}\\"")"",""(banner.file.folder,\\""{banner,file,folder}\\"")"",""(banner.file.size,\\""{banner,file,size}\\"")"",""(banner.file.uploadedBy,\\""{banner,file,uploadedBy}\\"")"",""(banner.file.url,\\""{banner,file,url}\\"")"",""(banner.owner,\\""{banner,owner}\\"")"",""(banner.sortOrder,\\""{banner,sortOrder}\\"")"",""(byEntitlement,{byEntitlement})"",""(can,{can})"",""(canAcceptTransfer,{canAcceptTransfer})"",""(canCreate,{canCreate})"",""(card,{card})"",""(card.alt,\\""{card,alt}\\"")"",""(card.aspectRatio,\\""{card,aspectRatio}\\"")"",""(card.displayName,\\""{card,displayName}\\"")"",""(card.file,\\""{card,file}\\"")"",""(card.file.createdAt,\\""{card,file,createdAt}\\"")"",""(card.file.id,\\""{card,file,id}\\"")"",""(card.file.mime,\\""{card,file,mime}\\"")"",""(card.file.name,\\""{card,file,name}\\"")"",""(card.file.folder,\\""{card,file,folder}\\"")"",""(card.file.size,\\""{card,file,size}\\"")"",""(card.file.uploadedBy,\\""{card,file,uploadedBy}\\"")"",""(card.file.url,\\""{card,file,url}\\"")"",""(card.owner,\\""{card,owner}\\"")"",""(card.sortOrder,\\""{card,sortOrder}\\"")"",""(createdAt,{createdAt})"",""(delete,{delete})"",""(description,{description})"",""(displayName,{displayName})"",""(enabled,{enabled})"",""(entitlements,{entitlements})"",""(entityType,{entityType})"",""(expiresAt,{expiresAt})"",""(externalRef,{externalRef})"",""(externalSubscriptionLinked,{externalSubscriptionLinked})"",""(facets,{facets})"",""(facets.name,\\""{facets,name}\\"")"",""(facets.namespace,\\""{facets,namespace}\\"")"",""(facets.value,\\""{facets,value}\\"")"",""(file,{file})"",""(homepages,{homepages})"",""(host,{host})"",""(hosted,{hosted})"",""(id,{id})"",""(kind,{kind})"",""(limit,{limit})"",""(location,{location})"",""(maxFileSize,{maxFileSize})"",""(message,{message})"",""(mime,{mime})"",""(name,{name})"",""(namespace,{namespace})"",""(notificationPrefs,{notificationPrefs})"",""(owner,{owner})"",""(packs,{packs})"",""(plan,{plan})"",""(planAssignments,{planAssignments})"",""(pricing,{pricing})"",""(privileges,{privileges})"",""(quotaBytes,{quotaBytes})"",""(reason,{reason})"",""(folder,{folder})"",""(remaining,{remaining})"",""(requiresContact,{requiresContact})"",""(role,{role})"",""(scope,{scope})"",""(settings,{settings})"",""(size,{size})"",""(sortOrder,{sortOrder})"",""(spaces,{spaces})"",""(storage,{storage})"",""(tagline,{tagline})"",""(tier,{tier})"",""(update,{update})"",""(uploadedBy,{uploadedBy})"",""(url,{url})"",""(usage,{usage})"",""(usedBytes,{usedBytes})"",""(value,{value})""}",{},{},"{""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='tags')::text||',{tags},{Tags},choice_set)""}",)')::public.authz_read_projection,'{"(,read,{READ},,)","(,update,{UPDATE},,)","(,delete,{DELETE},,)","(,message,{CREATE_MESSAGE},,)","(,invite,{INVITE},,)","(,readPII,{READ_USER_PII},,)"}','{"(ancestors,READ_META)","(closestReadable,READ_META)","(homepage,READ_META)","(space,READ_META)"}',NULL,NULL,'{"(ancestors,privilege,READ_META)","(closestReadable,privilege,READ)","(homepage,privilege,READ_META)","(space,privilege,READ_META)"}','{}','{}','{}','{}',NULL,NULL,'READ',NULL),
 (NULL,'account','true','false','true','account',NULL,'false',NULL,'{"handle":"none","entitlements":{"space-free":{"type":"flag","scope":"space","usage_priority":1},"space-plus":{"type":"flag","scope":"space","usage_priority":2},"space-premium":{"type":"flag","scope":"space","usage_priority":3},"account-space-free":{"type":"quantity","scope":"account","usage":{"source":"hosted_root_spaces","effective_entitlement":"space-free"},"creation_gate":true},"account-space-plus":{"type":"quantity","scope":"account","usage":{"source":"hosted_root_spaces","effective_entitlement":"space-plus"},"creation_gate":true},"account-space-premium":{"type":"quantity","scope":"account","usage":{"source":"hosted_root_spaces","effective_entitlement":"space-premium"},"creation_gate":true},"account-innovation-hub":{"scope":"account","type":"quantity","creation_gate":true,"usage":{"source":"hosted_catalogs","kind":"innovation_hub"}},"account-innovation-pack":{"scope":"account","type":"quantity","creation_gate":true,"usage":{"source":"hosted_catalogs","kind":"innovation_pack"}},"space-flag-memo-signing":{"type":"flag","scope":"space"},"space-flag-memo-multi-user":{"type":"flag","scope":"space"},"account-virtual-contributor":{"type":"quantity","scope":"account","usage":{"kind":"virtual_contributor","source":"hosted_actors"},"creation_gate":true},"space-flag-office-documents":{"type":"flag","scope":"space"},"space-flag-save-as-template":{"type":"flag","scope":"space"},"space-flag-whiteboard-multi-user":{"type":"flag","scope":"space"},"account-ai-assistant-tokens-month":{"type":"quantity","scope":"account","usage":{"source":"assistant_service_monthly_counter","owner_slice":11}},"space-flag-virtual-contributor-access":{"type":"flag","scope":"space"}},"about_title":{"required":true,"min":1,"max":128},"storage":{"default_bucket":{"max_file_size":15728640}}}','0','{anonymous,registered}','{}','true',NULL,NULL,'{}','{}',NULL,'{}',NULL,NULL,NULL,'{"(,read,{READ},,)","(,update,{UPDATE},,)","(,delete,{DELETE},,)","(,message,{CREATE_MESSAGE},,)","(,invite,{INVITE},,)","(,readPII,{READ_USER_PII},,)"}','{"(entitlements,READ_LICENSE)","(host,READ)","(hosted,READ)","(hosted.agents,READ)","(id,READ)","(planAssignments,READ_LICENSE)"}',NULL,NULL,'{"(agents,privilege,READ)","(homepages,privilege,READ_META)","(host,privilege,READ_META)","(packs,privilege,READ_META)","(spaces,privilege,READ_META)"}','{}','{application/pdf,application/vnd.ms-excel,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet,application/vnd.oasis.opendocument.spreadsheet,text/csv,text/calendar,application/msword,application/vnd.openxmlformats-officedocument.wordprocessingml.document,application/vnd.oasis.opendocument.text,application/rtf,application/vnd.ms-powerpoint,application/vnd.openxmlformats-officedocument.presentationml.presentation,application/vnd.oasis.opendocument.presentation,application/vnd.ms-powerpoint.presentation.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.slideshow,application/vnd.ms-powerpoint.slideshow.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.template,application/vnd.ms-powerpoint.template.macroEnabled.12,application/vnd.oasis.opendocument.graphics,image/bmp,image/jpg,image/jpeg,image/x-png,image/png,image/gif,image/webp,image/svg+xml,image/avif,image/heic,image/heif}','{}','{}',NULL,NULL,NULL,NULL),
 (NULL,'space','true','true','true','space',NULL,'true',NULL,'{"handle":"minted","boot_node":true,"messaging":{"matrix_space":true},"stage_move":{"target":"self","requires":"UPDATE"},"about_title":{"max":128,"min":3,"required":true},"entitlement":{"space":["account-space-free","account-space-plus","account-space-premium"]},"creator_roles":["member","lead","admin"],"hosting_grants":{"space":{"max_depth":0,"privilege_map":{"READ":"READ_META","READ_LICENSE":"READ_LICENSE"}}},"read_meta_filters":["ids","status","depths","public","parent","mostActiveDays"],"handle_rename_requires":["UPDATE_NAMEID"],"storage":{"default_bucket":{"max_file_size":15728640}},"stage_settings":{"max":8,"protected_first":0}}','0','{anonymous,registered}','{admin,lead}','true','member','invitee','{member}','{}',NULL,'{"(,account,,CREATE_SPACE,READ)","(,space,,CREATE_SUBSPACE,READ)"}',NULL,NULL,('("{""(Node,\\""{Space,Node}\\"",{})"",""(Space,\\""{Space,Node}\\"",{})"",""(Actor,\\""{GenericActor,Node,Actor}\\"",{})"",""(GenericActor,\\""{GenericActor,Node,Actor}\\"",{})""}","{""({about})"",""({can})""}","{""({node},Node)"",""({actor},Actor)""}","{""({parent},{parent},parent,Space,f)"",""({ancestors},{ancestors},ancestors,Node,f)"",""({closestReadable},{closestReadable},closestReadable,Node,f)"",""({space},{space},space,Space,f)"",""({homepage},{homepage},homepage,Space,f)""}",{can},"{""(self,t,,,)"",""(source,t,,,)"",""(root,,,,space)"",""(destination,,,,space)"",""(platform,,00000000-0000-0000-0000-000000000001,,)""}","{""(ID,\\""{\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)"",""(CUSTOM,\\""{\\""\\""({sortOrder})\\""\\"",\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)"",""(ALPHABETICAL,\\""{\\""\\""({pinned})\\""\\"",\\""\\""({displayName})\\""\\"",\\""\\""({id})\\""\\""}\\"",t,f,t,t,t,t)""}","(t,minted,f,{},{})","{""(actorType,{actorType})"",""(audience,{audience})"",""(avatar,{avatar})"",""(avatar.file.id,\\""{avatar,file,id}\\"")"",""(avatar.file.url,\\""{avatar,file,url}\\"")"",""(avatar.alt,\\""{avatar,alt}\\"")"",""(banner,{banner})"",""(banner.file.id,\\""{banner,file,id}\\"")"",""(banner.file.url,\\""{banner,file,url}\\"")"",""(banner.alt,\\""{banner,alt}\\"")"",""(can,{can})"",""(createdAt,{createdAt})"",""(depth,{depth})"",""(description,{description})"",""(displayName,{displayName})"",""(entitlements,{entitlements})"",""(entityType,{entityType})"",""(handle,{handle})"",""(id,{id})"",""(isContentPublic,{isContentPublic})"",""(kind,{kind})"",""(parent,{parent})"",""(pinned,{pinned})"",""(planAssignments,{planAssignments})"",""(about,{about})"",""(sortOrder,{sortOrder})"",""(status,{status})"",""(tagline,{tagline})"",""(tags,{tags})"",""(url,{url})"",""(closestReadable,{closestReadable})"",""(ancestors,{ancestors})"",""(space,{space})"",""(homepage,{homepage})"",""(activityScore,{activityScore})"",""(actor,{actor})"",""(allowedMimeTypes,{allowedMimeTypes})"",""(alt,{alt})"",""(answers,{answers})"",""(applicationForm,{applicationForm})"",""(aspectRatio,{aspectRatio})"",""(assignedAt,{assignedAt})"",""(autoAssignTo,{autoAssignTo})"",""(availableEvents,{availableEvents})"",""(avatar.aspectRatio,\\""{avatar,aspectRatio}\\"")"",""(avatar.displayName,\\""{avatar,displayName}\\"")"",""(avatar.file,\\""{avatar,file}\\"")"",""(avatar.file.createdAt,\\""{avatar,file,createdAt}\\"")"",""(avatar.file.mime,\\""{avatar,file,mime}\\"")"",""(avatar.file.name,\\""{avatar,file,name}\\"")"",""(avatar.file.folder,\\""{avatar,file,folder}\\"")"",""(avatar.file.size,\\""{avatar,file,size}\\"")"",""(avatar.file.uploadedBy,\\""{avatar,file,uploadedBy}\\"")"",""(avatar.owner,\\""{avatar,owner}\\"")"",""(avatar.sortOrder,\\""{avatar,sortOrder}\\"")"",""(banner.aspectRatio,\\""{banner,aspectRatio}\\"")"",""(banner.displayName,\\""{banner,displayName}\\"")"",""(banner.file,\\""{banner,file}\\"")"",""(banner.file.createdAt,\\""{banner,file,createdAt}\\"")"",""(banner.file.mime,\\""{banner,file,mime}\\"")"",""(banner.file.name,\\""{banner,file,name}\\"")"",""(banner.file.folder,\\""{banner,file,folder}\\"")"",""(banner.file.size,\\""{banner,file,size}\\"")"",""(banner.file.uploadedBy,\\""{banner,file,uploadedBy}\\"")"",""(banner.owner,\\""{banner,owner}\\"")"",""(banner.sortOrder,\\""{banner,sortOrder}\\"")"",""(card,{card})"",""(card.alt,\\""{card,alt}\\"")"",""(card.aspectRatio,\\""{card,aspectRatio}\\"")"",""(card.displayName,\\""{card,displayName}\\"")"",""(card.file,\\""{card,file}\\"")"",""(card.file.createdAt,\\""{card,file,createdAt}\\"")"",""(card.file.id,\\""{card,file,id}\\"")"",""(card.file.mime,\\""{card,file,mime}\\"")"",""(card.file.name,\\""{card,file,name}\\"")"",""(card.file.folder,\\""{card,file,folder}\\"")"",""(card.file.size,\\""{card,file,size}\\"")"",""(card.file.uploadedBy,\\""{card,file,uploadedBy}\\"")"",""(card.file.url,\\""{card,file,url}\\"")"",""(card.owner,\\""{card,owner}\\"")"",""(card.sortOrder,\\""{card,sortOrder}\\"")"",""(classifications,{classifications})"",""(classifications.id,\\""{classifications,id}\\"")"",""(classifications.label,\\""{classifications,label}\\"")"",""(classifications.selected,\\""{classifications,selected}\\"")"",""(classifications.selected.description,\\""{classifications,selected,description}\\"")"",""(classifications.selected.id,\\""{classifications,selected,id}\\"")"",""(classifications.selected.settings,\\""{classifications,selected,settings}\\"")"",""(classifications.selected.sortOrder,\\""{classifications,selected,sortOrder}\\"")"",""(classifications.selected.value,\\""{classifications,selected,value}\\"")"",""(classifications.settings,\\""{classifications,settings}\\"")"",""(classifications.values,\\""{classifications,values}\\"")"",""(classifications.values.description,\\""{classifications,values,description}\\"")"",""(classifications.values.id,\\""{classifications,values,id}\\"")"",""(classifications.values.settings,\\""{classifications,values,settings}\\"")"",""(classifications.values.sortOrder,\\""{classifications,values,sortOrder}\\"")"",""(classifications.values.value,\\""{classifications,values,value}\\"")"",""(createdBy,{createdBy})"",""(curated,{curated})"",""(curated.node,\\""{curated,node}\\"")"",""(curated.sortOrder,\\""{curated,sortOrder}\\"")"",""(currentStage,{currentStage})"",""(currentStage.defaultTemplate,\\""{currentStage,defaultTemplate}\\"")"",""(currentStage.description,\\""{currentStage,description}\\"")"",""(currentStage.id,\\""{currentStage,id}\\"")"",""(currentStage.name,\\""{currentStage,name}\\"")"",""(currentStage.postCount,\\""{currentStage,postCount}\\"")"",""(currentStage.settings,\\""{currentStage,settings}\\"")"",""(currentStage.sortOrder,\\""{currentStage,sortOrder}\\"")"",""(decidedAt,{decidedAt})"",""(decidedBy,{decidedBy})"",""(defaultTemplate,{defaultTemplate})"",""(delete,{delete})"",""(direction,{direction})"",""(email,{email})"",""(enabled,{enabled})"",""(entitlements.limit,\\""{entitlements,limit}\\"")"",""(entitlements.name,\\""{entitlements,name}\\"")"",""(entitlements.usage,\\""{entitlements,usage}\\"")"",""(expiresAt,{expiresAt})"",""(externalRef,{externalRef})"",""(facets,{facets})"",""(facets.name,\\""{facets,name}\\"")"",""(facets.namespace,\\""{facets,namespace}\\"")"",""(facets.value,\\""{facets,value}\\"")"",""(file,{file})"",""(guidelines,{guidelines})"",""(host,{host})"",""(label,{label})"",""(language,{language})"",""(leads,{leads})"",""(limit,{limit})"",""(links,{links})"",""(links.description,\\""{links,description}\\"")"",""(links.file,\\""{links,file}\\"")"",""(links.file.createdAt,\\""{links,file,createdAt}\\"")"",""(links.file.id,\\""{links,file,id}\\"")"",""(links.file.mime,\\""{links,file,mime}\\"")"",""(links.file.name,\\""{links,file,name}\\"")"",""(links.file.folder,\\""{links,file,folder}\\"")"",""(links.file.size,\\""{links,file,size}\\"")"",""(links.file.uploadedBy,\\""{links,file,uploadedBy}\\"")"",""(links.file.url,\\""{links,file,url}\\"")"",""(links.id,\\""{links,id}\\"")"",""(links.role,\\""{links,role}\\"")"",""(links.sortOrder,\\""{links,sortOrder}\\"")"",""(links.title,\\""{links,title}\\"")"",""(links.uri,\\""{links,uri}\\"")"",""(listed,{listed})"",""(location,{location})"",""(max,{max})"",""(maxFileSize,{maxFileSize})"",""(memberCount,{memberCount})"",""(membership,{membership})"",""(membership.request,\\""{membership,request}\\"")"",""(membership.request.actor,\\""{membership,request,actor}\\"")"",""(membership.request.answers,\\""{membership,request,answers}\\"")"",""(membership.request.availableEvents,\\""{membership,request,availableEvents}\\"")"",""(membership.request.createdAt,\\""{membership,request,createdAt}\\"")"",""(membership.request.createdBy,\\""{membership,request,createdBy}\\"")"",""(membership.request.decidedAt,\\""{membership,request,decidedAt}\\"")"",""(membership.request.decidedBy,\\""{membership,request,decidedBy}\\"")"",""(membership.request.direction,\\""{membership,request,direction}\\"")"",""(membership.request.email,\\""{membership,request,email}\\"")"",""(membership.request.id,\\""{membership,request,id}\\"")"",""(membership.request.language,\\""{membership,request,language}\\"")"",""(membership.request.message,\\""{membership,request,message}\\"")"",""(membership.request.profileCreated,\\""{membership,request,profileCreated}\\"")"",""(membership.request.resource,\\""{membership,request,resource}\\"")"",""(membership.request.roles,\\""{membership,request,roles}\\"")"",""(membership.request.space,\\""{membership,request,space}\\"")"",""(membership.request.state,\\""{membership,request,state}\\"")"",""(membership.request.updatedAt,\\""{membership,request,updatedAt}\\"")"",""(membership.request.withheldRoles,\\""{membership,request,withheldRoles}\\"")"",""(membership.request.withheldRoles.reason,\\""{membership,request,withheldRoles,reason}\\"")"",""(membership.request.withheldRoles.role,\\""{membership,request,withheldRoles,role}\\"")"",""(membership.request.wouldJoin,\\""{membership,request,wouldJoin}\\"")"",""(membership.request.wouldJoin.displayName,\\""{membership,request,wouldJoin,displayName}\\"")"",""(membership.request.wouldJoin.url,\\""{membership,request,wouldJoin,url}\\"")"",""(membership.roles,\\""{membership,roles}\\"")"",""(membership.status,\\""{membership,status}\\"")"",""(membership.wouldJoin,\\""{membership,wouldJoin}\\"")"",""(membership.wouldJoin.displayName,\\""{membership,wouldJoin,displayName}\\"")"",""(membership.wouldJoin.url,\\""{membership,wouldJoin,url}\\"")"",""(message,{message})"",""(mime,{mime})"",""(min,{min})"",""(name,{name})"",""(namespace,{namespace})"",""(node,{node})"",""(originTemplate,{originTemplate})"",""(owner,{owner})"",""(plan,{plan})"",""(planAssignments.assignedAt,\\""{planAssignments,assignedAt}\\"")"",""(planAssignments.expiresAt,\\""{planAssignments,expiresAt}\\"")"",""(planAssignments.externalRef,\\""{planAssignments,externalRef}\\"")"",""(planAssignments.id,\\""{planAssignments,id}\\"")"",""(planAssignments.plan,\\""{planAssignments,plan}\\"")"",""(planAssignments.plan.autoAssignTo,\\""{planAssignments,plan,autoAssignTo}\\"")"",""(planAssignments.plan.enabled,\\""{planAssignments,plan,enabled}\\"")"",""(planAssignments.plan.entitlements,\\""{planAssignments,plan,entitlements}\\"")"",""(planAssignments.plan.entitlements.limit,\\""{planAssignments,plan,entitlements,limit}\\"")"",""(planAssignments.plan.entitlements.name,\\""{planAssignments,plan,entitlements,name}\\"")"",""(planAssignments.plan.entitlements.usage,\\""{planAssignments,plan,entitlements,usage}\\"")"",""(planAssignments.plan.id,\\""{planAssignments,plan,id}\\"")"",""(planAssignments.plan.name,\\""{planAssignments,plan,name}\\"")"",""(planAssignments.plan.pricing,\\""{planAssignments,plan,pricing}\\"")"",""(planAssignments.plan.requiresContact,\\""{planAssignments,plan,requiresContact}\\"")"",""(planAssignments.plan.scope,\\""{planAssignments,plan,scope}\\"")"",""(planAssignments.plan.sortOrder,\\""{planAssignments,plan,sortOrder}\\"")"",""(planAssignments.plan.tier,\\""{planAssignments,plan,tier}\\"")"",""(postCount,{postCount})"",""(pricing,{pricing})"",""(privileges,{privileges})"",""(profileCreated,{profileCreated})"",""(protectedFirst,{protectedFirst})"",""(quotaBytes,{quotaBytes})"",""(reason,{reason})"",""(folder,{folder})"",""(request,{request})"",""(requiresContact,{requiresContact})"",""(resource,{resource})"",""(role,{role})"",""(roles,{roles})"",""(scope,{scope})"",""(searchVisibility,{searchVisibility})"",""(selected,{selected})"",""(settings,{settings})"",""(size,{size})"",""(stagePolicy,{stagePolicy})"",""(stagePolicy.max,\\""{stagePolicy,max}\\"")"",""(stagePolicy.min,\\""{stagePolicy,min}\\"")"",""(stagePolicy.protectedFirst,\\""{stagePolicy,protectedFirst}\\"")"",""(stages,{stages})"",""(stages.defaultTemplate,\\""{stages,defaultTemplate}\\"")"",""(stages.description,\\""{stages,description}\\"")"",""(stages.id,\\""{stages,id}\\"")"",""(stages.name,\\""{stages,name}\\"")"",""(stages.postCount,\\""{stages,postCount}\\"")"",""(stages.settings,\\""{stages,settings}\\"")"",""(stages.sortOrder,\\""{stages,sortOrder}\\"")"",""(state,{state})"",""(storage,{storage})"",""(storage.allowedMimeTypes,\\""{storage,allowedMimeTypes}\\"")"",""(storage.can,\\""{storage,can}\\"")"",""(storage.maxFileSize,\\""{storage,maxFileSize}\\"")"",""(storage.quotaBytes,\\""{storage,quotaBytes}\\"")"",""(storage.usedBytes,\\""{storage,usedBytes}\\"")"",""(subdomain,{subdomain})"",""(subspaces,{subspaces})"",""(templateCount,{templateCount})"",""(tier,{tier})"",""(title,{title})"",""(update,{update})"",""(updatedAt,{updatedAt})"",""(uploadedBy,{uploadedBy})"",""(uri,{uri})"",""(usage,{usage})"",""(usedBytes,{usedBytes})"",""(value,{value})"",""(values,{values})"",""(videoCallUrl,{videoCallUrl})"",""(withheldRoles,{withheldRoles})"",""(wouldJoin,{wouldJoin})"",""(lastActivityAt,{lastActivityAt})""}","{""({id})"",""({handle})"",""({status})"",""({depth})""}",{},"{""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='tags')::text||',{tags},{Tags},choice_set)""}","('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='space_settings')::text||',{settings},""{Details,settings}"",setting)")')::public.authz_read_projection,'{"(,read,,\"{\"\"(self,READ)\"\"}\",\"{Node,Space}\")","(,archive,,\"{\"\"(self,ACCOUNT_LICENSE_MANAGE)\"\"}\",\"{Node,Space}\")","(,createPost,,\"{\"\"(self,CREATE_CALLOUT)\"\"}\",\"{Node,Space}\")","(,createSubspace,,\"{\"\"(self,CREATE_SUBSPACE)\"\"}\",\"{Node,Space}\")","(,createDocument,,\"{\"\"(self,CREATE)\"\"}\",\"{Node,Space}\")","(,invite,,\"{\"\"(self,INVITE)\"\"}\",\"{Node,Space}\")","(,manageMembers,,\"{\"\"(self,GRANT)\"\"}\",\"{Node,Space}\")","(,manageTemplates,,\"{\"\"(self,READ)\"\",\"\"(root,UPDATE)\"\"}\",\"{Node,Space}\")","(,upload,,\"{\"\"(self,FILE_UPLOAD)\"\"}\",\"{Node,Space}\")","(,readActivity,,\"{\"\"(self,READ)\"\",\"\"(platform,READ_USERS)\"\"}\",\"{Node,Space}\")","(,join,,\"{\"\"(self,JOIN)\"\"}\",\"{Node,Space}\")","(,apply,,\"{\"\"(self,APPLY)\"\"}\",\"{Node,Space}\")","(,update,,\"{\"\"(self,UPDATE)\"\"}\",\"{Node,Space}\")","(,delete,,\"{\"\"(self,DELETE)\"\"}\",\"{Node,Space}\")","(,createEvent,,\"{\"\"(self,CREATE)\"\"}\",\"{Node,Space}\")","(,manageStages,,\"{\"\"(self,UPDATE_INNOVATION_FLOW)\"\"}\",\"{Node,Space}\")","(,saveAsTemplate,,\"{\"\"(source,UPDATE)\"\",\"\"(destination,CREATE)\"\"}\",\"{Node,Space}\")","(,read,{READ},,\"{Actor,GenericActor}\")","(,update,{UPDATE},,\"{Actor,GenericActor}\")","(,delete,{DELETE},,\"{Actor,GenericActor}\")","(,message,{CREATE_MESSAGE},,\"{Actor,GenericActor}\")","(,invite,{INVITE},,\"{Actor,GenericActor}\")","(,readPII,{READ_USER_PII},,\"{Actor,GenericActor}\")","(,editPlatformSettings,,\"{\"\"(self,ACCOUNT_LICENSE_MANAGE)\"\"}\",\"{Node,Space}\")"}','{"(actorType,READ_META)","(applicationForm,READ_META)","(ancestors,READ_META)","(avatar,READ_META)","(avatar.alt,READ_META)","(avatar.file.id,READ_META)","(avatar.file.url,READ_META)","(banner,READ_META)","(banner.alt,READ_META)","(banner.file.id,READ_META)","(banner.file.url,READ_META)","(card,READ_META)","(card.alt,READ_META)","(card.file.id,READ_META)","(card.file.url,READ_META)","(closestReadable,READ_META)","(description,READ_META)","(displayName,READ_META)","(entitlements,READ_LICENSE)","(facets,READ_META)","(homepage,READ_META)","(host,READ_META)","(leads,READ_META)","(links,READ_META)","(location,READ_META)","(membership,READ_META)","(membership.status,READ_META)","(parent,READ_META)","(planAssignments,READ_LICENSE)","(space,READ_META)","(tagline,READ_META)","(promote,PLATFORM_PROMOTE_MANAGE)","(core.link_role.bsky,READ_META)","(core.link_role.cta,READ_META)","(core.link_role.github,READ_META)","(core.link_role.guidelines,READ_META)","(core.link_role.item,READ_META)","(core.link_role.linkedin,READ_META)","(core.link_role.reference,READ_META)","(core.link_role.website,READ_META)","(core.classification,READ_META)"}','{id,entityType,handle,url,kind,status,createdAt,about,tags,depth,isContentPublic,can,audience,pinned,sortOrder,memberCount,classifications}','{promote}','{"(ancestors,privilege,READ_META)","(closestReadable,privilege,READ)","(homepage,privilege,READ_META)","(parent,privilege,READ_META)","(space,privilege,READ_META)"}','{}','{application/pdf,application/vnd.ms-excel,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet,application/vnd.oasis.opendocument.spreadsheet,text/csv,text/calendar,application/msword,application/vnd.openxmlformats-officedocument.wordprocessingml.document,application/vnd.oasis.opendocument.text,application/rtf,application/vnd.ms-powerpoint,application/vnd.openxmlformats-officedocument.presentationml.presentation,application/vnd.oasis.opendocument.presentation,application/vnd.ms-powerpoint.presentation.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.slideshow,application/vnd.ms-powerpoint.slideshow.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.template,application/vnd.ms-powerpoint.template.macroEnabled.12,application/vnd.oasis.opendocument.graphics,image/bmp,image/jpg,image/jpeg,image/x-png,image/png,image/gif,image/webp,image/svg+xml,image/avif,image/heic,image/heif}','{}','{}',NULL,NULL,NULL,'member'),
 (NULL,'knowledge_base','false','false','true',NULL,NULL,'false',NULL,'{"handle":"none","boot_node":true,"about_title":{"required":true,"min":3,"max":128},"messaging":{"matrix_space":true},"storage":{"default_bucket":{"max_file_size":15728640}}}','0',NULL,'{}','true',NULL,NULL,'{}','{}',NULL,'{}',NULL,NULL,'("{""(Node,\\""{KnowledgeBase,Node}\\"",{})"",""(KnowledgeBase,\\""{KnowledgeBase,Node}\\"",{})""}","{""({about})""}","{""({node},Node)""}","{""({ancestors},{ancestors},ancestors,Node,f)"",""({closestReadable},{closestReadable},closestReadable,Node,f)"",""({space},{space},space,Space,f)"",""({homepage},{homepage},homepage,InnovationHub,f)""}",,{},"{""(ID,\\""{\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)""}","(t,none,f,{},{})","{""(closestReadable,{closestReadable})"",""(ancestors,{ancestors})"",""(space,{space})"",""(homepage,{homepage})"",""(about,{about})"",""(alt,{alt})"",""(aspectRatio,{aspectRatio})"",""(avatar,{avatar})"",""(avatar.alt,\\""{avatar,alt}\\"")"",""(avatar.aspectRatio,\\""{avatar,aspectRatio}\\"")"",""(avatar.displayName,\\""{avatar,displayName}\\"")"",""(avatar.file,\\""{avatar,file}\\"")"",""(avatar.file.createdAt,\\""{avatar,file,createdAt}\\"")"",""(avatar.file.id,\\""{avatar,file,id}\\"")"",""(avatar.file.mime,\\""{avatar,file,mime}\\"")"",""(avatar.file.name,\\""{avatar,file,name}\\"")"",""(avatar.file.folder,\\""{avatar,file,folder}\\"")"",""(avatar.file.size,\\""{avatar,file,size}\\"")"",""(avatar.file.uploadedBy,\\""{avatar,file,uploadedBy}\\"")"",""(avatar.file.url,\\""{avatar,file,url}\\"")"",""(avatar.owner,\\""{avatar,owner}\\"")"",""(avatar.sortOrder,\\""{avatar,sortOrder}\\"")"",""(banner,{banner})"",""(banner.alt,\\""{banner,alt}\\"")"",""(banner.aspectRatio,\\""{banner,aspectRatio}\\"")"",""(banner.displayName,\\""{banner,displayName}\\"")"",""(banner.file,\\""{banner,file}\\"")"",""(banner.file.createdAt,\\""{banner,file,createdAt}\\"")"",""(banner.file.id,\\""{banner,file,id}\\"")"",""(banner.file.mime,\\""{banner,file,mime}\\"")"",""(banner.file.name,\\""{banner,file,name}\\"")"",""(banner.file.folder,\\""{banner,file,folder}\\"")"",""(banner.file.size,\\""{banner,file,size}\\"")"",""(banner.file.uploadedBy,\\""{banner,file,uploadedBy}\\"")"",""(banner.file.url,\\""{banner,file,url}\\"")"",""(banner.owner,\\""{banner,owner}\\"")"",""(banner.sortOrder,\\""{banner,sortOrder}\\"")"",""(card,{card})"",""(card.alt,\\""{card,alt}\\"")"",""(card.aspectRatio,\\""{card,aspectRatio}\\"")"",""(card.displayName,\\""{card,displayName}\\"")"",""(card.file,\\""{card,file}\\"")"",""(card.file.createdAt,\\""{card,file,createdAt}\\"")"",""(card.file.id,\\""{card,file,id}\\"")"",""(card.file.mime,\\""{card,file,mime}\\"")"",""(card.file.name,\\""{card,file,name}\\"")"",""(card.file.folder,\\""{card,file,folder}\\"")"",""(card.file.size,\\""{card,file,size}\\"")"",""(card.file.uploadedBy,\\""{card,file,uploadedBy}\\"")"",""(card.file.url,\\""{card,file,url}\\"")"",""(card.owner,\\""{card,owner}\\"")"",""(card.sortOrder,\\""{card,sortOrder}\\"")"",""(createdAt,{createdAt})"",""(description,{description})"",""(displayName,{displayName})"",""(entityType,{entityType})"",""(facets,{facets})"",""(facets.name,\\""{facets,name}\\"")"",""(facets.namespace,\\""{facets,namespace}\\"")"",""(facets.value,\\""{facets,value}\\"")"",""(file,{file})"",""(id,{id})"",""(location,{location})"",""(mime,{mime})"",""(name,{name})"",""(namespace,{namespace})"",""(owner,{owner})"",""(folder,{folder})"",""(role,{role})"",""(size,{size})"",""(sortOrder,{sortOrder})"",""(tagline,{tagline})"",""(uploadedBy,{uploadedBy})"",""(url,{url})"",""(value,{value})""}",{},{},{},)','{"(,update,,\"{\"\"(self,UPDATE)\"\"}\",\"{Node,KnowledgeBase}\")","(,delete,,\"{\"\"(self,DELETE)\"\"}\",\"{Node,KnowledgeBase}\")"}','{"(ancestors,READ_META)","(closestReadable,READ_META)","(homepage,READ_META)","(space,READ_META)"}',NULL,NULL,'{"(ancestors,privilege,READ_META)","(closestReadable,privilege,READ)","(homepage,privilege,READ_META)","(space,privilege,READ_META)"}','{}','{application/pdf,application/vnd.ms-excel,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet,application/vnd.oasis.opendocument.spreadsheet,text/csv,text/calendar,application/msword,application/vnd.openxmlformats-officedocument.wordprocessingml.document,application/vnd.oasis.opendocument.text,application/rtf,application/vnd.ms-powerpoint,application/vnd.openxmlformats-officedocument.presentationml.presentation,application/vnd.oasis.opendocument.presentation,application/vnd.ms-powerpoint.presentation.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.slideshow,application/vnd.ms-powerpoint.slideshow.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.template,application/vnd.ms-powerpoint.template.macroEnabled.12,application/vnd.oasis.opendocument.graphics,image/bmp,image/jpg,image/jpeg,image/x-png,image/png,image/gif,image/webp,image/svg+xml,image/avif,image/heic,image/heif}','{}','{}',NULL,NULL,NULL,NULL),
 (NULL,'post','false','true','true','post',NULL,'false',NULL,'{"handle":"minted","boot_node":true,"stage_move":{"target":"stage_owner","requires":"MOVE_TASK"},"about_title":{"max":128,"min":3,"required":true},"handle_rename_requires":["UPDATE"],"storage":{"default_bucket":{"max_file_size":15728640}},"stage_settings":{"max":20,"protected_first":1},"reference_sources":{"author":{"self":["entity","created_by"]},"publishedBy":{"self":["post","published_by"]}}}','0',NULL,'{}','true',NULL,NULL,'{}','{}',NULL,'{"(event,space,,CREATE,)","(form,space,,CREATE,)","(,space,,CREATE_CALLOUT,)","(,knowledge_base,,CREATE_CALLOUT,)","(,post,,CONTRIBUTE,)","(,forum_category,,CREATE,)","(,template,,CREATE,)"}',NULL,NULL,('("{""(Node,\\""{Post,Node}\\"",{})"",""(Post,\\""{Post,Node}\\"",{})""}","{""({about})"",""({can})""}","{""({node},Node)""}","{""({ancestors},{ancestors},ancestors,Node,f)"",""({closestReadable},{closestReadable},closestReadable,Node,f)"",""({space},{space},space,Space,f)"",""({homepage},{homepage},homepage,Space,f)""}",{can},{},"{""(ID,\\""{\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)"",""(MANUAL,\\""{\\""\\""({sortOrder})\\""\\"",\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)"",""(NEWEST,\\""{\\""\\""({createdAt})\\""\\"",\\""\\""({id})\\""\\""}\\"",t,t,t,t,f,f)"",""(OLDEST,\\""{\\""\\""({createdAt})\\""\\"",\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)"",""(MOST_ACTIVE,\\""{\\""\\""({responseCount})\\""\\"",\\""\\""(\\\\\\\\\\""\\""{room,messageCount}\\\\\\\\\\""\\"")\\""\\"",\\""\\""({id})\\""\\""}\\"",t,t,f,t,t,f)""}","(t,minted,f,{},{})","{""(closestReadable,{closestReadable})"",""(ancestors,{ancestors})"",""(space,{space})"",""(homepage,{homepage})"",""(about,{about})"",""(actor,{actor})"",""(allDay,{allDay})"",""(allowed,{allowed})"",""(alt,{alt})"",""(answers,{answers})"",""(aspectRatio,{aspectRatio})"",""(at,{at})"",""(author,{author})"",""(availableEvents,{availableEvents})"",""(avatar,{avatar})"",""(avatar.alt,\\""{avatar,alt}\\"")"",""(avatar.aspectRatio,\\""{avatar,aspectRatio}\\"")"",""(avatar.displayName,\\""{avatar,displayName}\\"")"",""(avatar.file,\\""{avatar,file}\\"")"",""(avatar.file.createdAt,\\""{avatar,file,createdAt}\\"")"",""(avatar.file.id,\\""{avatar,file,id}\\"")"",""(avatar.file.mime,\\""{avatar,file,mime}\\"")"",""(avatar.file.name,\\""{avatar,file,name}\\"")"",""(avatar.file.folder,\\""{avatar,file,folder}\\"")"",""(avatar.file.size,\\""{avatar,file,size}\\"")"",""(avatar.file.uploadedBy,\\""{avatar,file,uploadedBy}\\"")"",""(avatar.file.url,\\""{avatar,file,url}\\"")"",""(avatar.owner,\\""{avatar,owner}\\"")"",""(avatar.sortOrder,\\""{avatar,sortOrder}\\"")"",""(banner,{banner})"",""(banner.alt,\\""{banner,alt}\\"")"",""(banner.aspectRatio,\\""{banner,aspectRatio}\\"")"",""(banner.displayName,\\""{banner,displayName}\\"")"",""(banner.file,\\""{banner,file}\\"")"",""(banner.file.createdAt,\\""{banner,file,createdAt}\\"")"",""(banner.file.id,\\""{banner,file,id}\\"")"",""(banner.file.mime,\\""{banner,file,mime}\\"")"",""(banner.file.name,\\""{banner,file,name}\\"")"",""(banner.file.folder,\\""{banner,file,folder}\\"")"",""(banner.file.size,\\""{banner,file,size}\\"")"",""(banner.file.uploadedBy,\\""{banner,file,uploadedBy}\\"")"",""(banner.file.url,\\""{banner,file,url}\\"")"",""(banner.owner,\\""{banner,owner}\\"")"",""(banner.sortOrder,\\""{banner,sortOrder}\\"")"",""(calendarLinks,{calendarLinks})"",""(calendarLinks.provider,\\""{calendarLinks,provider}\\"")"",""(calendarLinks.url,\\""{calendarLinks,url}\\"")"",""(can,{can})"",""(card,{card})"",""(card.alt,\\""{card,alt}\\"")"",""(card.aspectRatio,\\""{card,aspectRatio}\\"")"",""(card.displayName,\\""{card,displayName}\\"")"",""(card.file,\\""{card,file}\\"")"",""(card.file.createdAt,\\""{card,file,createdAt}\\"")"",""(card.file.id,\\""{card,file,id}\\"")"",""(card.file.mime,\\""{card,file,mime}\\"")"",""(card.file.name,\\""{card,file,name}\\"")"",""(card.file.folder,\\""{card,file,folder}\\"")"",""(card.file.size,\\""{card,file,size}\\"")"",""(card.file.uploadedBy,\\""{card,file,uploadedBy}\\"")"",""(card.file.url,\\""{card,file,url}\\"")"",""(card.owner,\\""{card,owner}\\"")"",""(card.sortOrder,\\""{card,sortOrder}\\"")"",""(columnPolicy,{columnPolicy})"",""(columnPolicy.max,\\""{columnPolicy,max}\\"")"",""(columnPolicy.min,\\""{columnPolicy,min}\\"")"",""(columnPolicy.protectedFirst,\\""{columnPolicy,protectedFirst}\\"")"",""(columns,{columns})"",""(columns.defaultTemplate,\\""{columns,defaultTemplate}\\"")"",""(columns.description,\\""{columns,description}\\"")"",""(columns.id,\\""{columns,id}\\"")"",""(columns.name,\\""{columns,name}\\"")"",""(columns.postCount,\\""{columns,postCount}\\"")"",""(columns.settings,\\""{columns,settings}\\"")"",""(columns.sortOrder,\\""{columns,sortOrder}\\"")"",""(commentsEnabled,{commentsEnabled})"",""(content,{content})"",""(contentKind,{contentKind})"",""(contributors,{contributors})"",""(count,{count})"",""(counts,{counts})"",""(counts.count,\\""{counts,count}\\"")"",""(counts.type,\\""{counts,type}\\"")"",""(createdAt,{createdAt})"",""(deadline,{deadline})"",""(defaultTemplate,{defaultTemplate})"",""(delete,{delete})"",""(description,{description})"",""(displayName,{displayName})"",""(document,{document})"",""(emoji,{emoji})"",""(emojis,{emojis})"",""(endsAt,{endsAt})"",""(endsOn,{endsOn})"",""(entityType,{entityType})"",""(facets,{facets})"",""(facets.name,\\""{facets,name}\\"")"",""(facets.namespace,\\""{facets,namespace}\\"")"",""(facets.value,\\""{facets,value}\\"")"",""(file,{file})"",""(handle,{handle})"",""(hasHiddenSpaces,{hasHiddenSpaces})"",""(id,{id})"",""(images,{images})"",""(images.alt,\\""{images,alt}\\"")"",""(images.aspectRatio,\\""{images,aspectRatio}\\"")"",""(images.displayName,\\""{images,displayName}\\"")"",""(images.file,\\""{images,file}\\"")"",""(images.file.createdAt,\\""{images,file,createdAt}\\"")"",""(images.file.id,\\""{images,file,id}\\"")"",""(images.file.mime,\\""{images,file,mime}\\"")"",""(images.file.name,\\""{images,file,name}\\"")"",""(images.file.folder,\\""{images,file,folder}\\"")"",""(images.file.size,\\""{images,file,size}\\"")"",""(images.file.uploadedBy,\\""{images,file,uploadedBy}\\"")"",""(images.file.url,\\""{images,file,url}\\"")"",""(images.owner,\\""{images,owner}\\"")"",""(images.sortOrder,\\""{images,sortOrder}\\"")"",""(labels,{labels})"",""(labels.description,\\""{labels,description}\\"")"",""(labels.id,\\""{labels,id}\\"")"",""(labels.settings,\\""{labels,settings}\\"")"",""(labels.sortOrder,\\""{labels,sortOrder}\\"")"",""(labels.value,\\""{labels,value}\\"")"",""(link,{link})"",""(link.description,\\""{link,description}\\"")"",""(link.file,\\""{link,file}\\"")"",""(link.file.createdAt,\\""{link,file,createdAt}\\"")"",""(link.file.id,\\""{link,file,id}\\"")"",""(link.file.mime,\\""{link,file,mime}\\"")"",""(link.file.name,\\""{link,file,name}\\"")"",""(link.file.folder,\\""{link,file,folder}\\"")"",""(link.file.size,\\""{link,file,size}\\"")"",""(link.file.uploadedBy,\\""{link,file,uploadedBy}\\"")"",""(link.file.url,\\""{link,file,url}\\"")"",""(link.id,\\""{link,id}\\"")"",""(link.role,\\""{link,role}\\"")"",""(link.sortOrder,\\""{link,sortOrder}\\"")"",""(link.title,\\""{link,title}\\"")"",""(link.uri,\\""{link,uri}\\"")"",""(links,{links})"",""(links.description,\\""{links,description}\\"")"",""(links.file,\\""{links,file}\\"")"",""(links.file.createdAt,\\""{links,file,createdAt}\\"")"",""(links.file.id,\\""{links,file,id}\\"")"",""(links.file.mime,\\""{links,file,mime}\\"")"",""(links.file.name,\\""{links,file,name}\\"")"",""(links.file.folder,\\""{links,file,folder}\\"")"",""(links.file.size,\\""{links,file,size}\\"")"",""(links.file.uploadedBy,\\""{links,file,uploadedBy}\\"")"",""(links.file.url,\\""{links,file,url}\\"")"",""(links.id,\\""{links,id}\\"")"",""(links.role,\\""{links,role}\\"")"",""(links.sortOrder,\\""{links,sortOrder}\\"")"",""(links.title,\\""{links,title}\\"")"",""(links.uri,\\""{links,uri}\\"")"",""(location,{location})"",""(max,{max})"",""(mime,{mime})"",""(min,{min})"",""(mine,{mine})"",""(myReaction,{myReaction})"",""(myReactionEmoji,{myReactionEmoji})"",""(myResponseCount,{myResponseCount})"",""(myVotes,{myVotes})"",""(name,{name})"",""(namespace,{namespace})"",""(options,{options})"",""(options.id,\\""{options,id}\\"")"",""(options.mine,\\""{options,mine}\\"")"",""(options.percentage,\\""{options,percentage}\\"")"",""(options.sortOrder,\\""{options,sortOrder}\\"")"",""(options.value,\\""{options,value}\\"")"",""(options.voters,\\""{options,voters}\\"")"",""(options.votes,\\""{options,votes}\\"")"",""(originTemplate,{originTemplate})"",""(owner,{owner})"",""(parentPost,{parentPost})"",""(percentage,{percentage})"",""(pinned,{pinned})"",""(postCount,{postCount})"",""(privileges,{privileges})"",""(protectedFirst,{protectedFirst})"",""(provider,{provider})"",""(publishedAt,{publishedAt})"",""(publishedBy,{publishedBy})"",""(question,{question})"",""(questions,{questions})"",""(reactions,{reactions})"",""(reactions.allowed,\\""{reactions,allowed}\\"")"",""(reactions.emojis,\\""{reactions,emojis}\\"")"",""(reactions.myReactionEmoji,\\""{reactions,myReactionEmoji}\\"")"",""(reactions.reactors,\\""{reactions,reactors}\\"")"",""(reactions.reactors.actor,\\""{reactions,reactors,actor}\\"")"",""(reactions.reactors.at,\\""{reactions,reactors,at}\\"")"",""(reactions.reactors.emoji,\\""{reactions,reactors,emoji}\\"")"",""(reactions.total,\\""{reactions,total}\\"")"",""(reactors,{reactors})"",""(folder,{folder})"",""(responseCount,{responseCount})"",""(responseDefaults,{responseDefaults})"",""(responseKind,{responseKind})"",""(responsePolicy,{responsePolicy})"",""(responses,{responses})"",""(role,{role})"",""(rollUp,{rollUp})"",""(room,{room})"",""(settings,{settings})"",""(size,{size})"",""(sortOrder,{sortOrder})"",""(spaces,{spaces})"",""(stage,{stage})"",""(stage.defaultTemplate,\\""{stage,defaultTemplate}\\"")"",""(stage.description,\\""{stage,description}\\"")"",""(stage.id,\\""{stage,id}\\"")"",""(stage.name,\\""{stage,name}\\"")"",""(stage.postCount,\\""{stage,postCount}\\"")"",""(stage.settings,\\""{stage,settings}\\"")"",""(stage.sortOrder,\\""{stage,sortOrder}\\"")"",""(startsAt,{startsAt})"",""(startsOn,{startsOn})"",""(status,{status})"",""(tagline,{tagline})"",""(tags,{tags})"",""(timezone,{timezone})"",""(title,{title})"",""(total,{total})"",""(totalVotes,{totalVotes})"",""(type,{type})"",""(update,{update})"",""(updatedAt,{updatedAt})"",""(uploadedBy,{uploadedBy})"",""(uri,{uri})"",""(url,{url})"",""(value,{value})"",""(voters,{voters})"",""(votes,{votes})""}",{},{},"{""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='tags')::text||',{tags},{Tags},choice_set)""}",)')::public.authz_read_projection,'{"(,read,,\"{\"\"(self,READ)\"\"}\",\"{Node,Post}\")","(,update,,\"{\"\"(self,UPDATE)\"\"}\",\"{Node,Post}\")","(,delete,,\"{\"\"(self,DELETE)\"\"}\",\"{Node,Post}\")","(,move,,\"{\"\"(self,MOVE)\"\"}\",\"{Node,Post}\")","(,moveTask,,\"{\"\"(self,MOVE_TASK)\"\"}\",\"{Node,Post}\")","(,share,,\"{\"\"(self,PUBLIC_SHARE)\"\"}\",\"{Node,Post}\")","(,publish,,\"{\"\"(self,UPDATE)\"\"}\",\"{Node,Post}\")","(,manageColumns,,\"{\"\"(self,UPDATE)\"\"}\",\"{Node,Post}\")","(,react,,\"{\"\"(self,CONTRIBUTE)\"\"}\",\"{Node,Post}\")","(,vote,,\"{\"\"(self,CONTRIBUTE)\"\"}\",\"{Node,Post}\")","(,respond,,\"{\"\"(self,CONTRIBUTE)\"\"}\",\"{Node,Post}\")","(,comment,,\"{\"\"(comments,CREATE_MESSAGE)\"\"}\",\"{Node,Post}\")","(,saveAsTemplate,,\"{\"\"(source,UPDATE)\"\",\"\"(destination,CREATE)\"\"}\",\"{Node,Post}\")","(,moderateResponses,,\"{\"\"(space,CREATE)\"\"}\",\"{Node,Post}\")","(,readAllResponses,,\"{\"\"(responses,READ_RESPONSES)\"\"}\",\"{Node,Post}\")"}','{"(ancestors,READ_META)","(closestReadable,READ_META)","(homepage,READ_META)","(space,READ_META)"}','{}',NULL,'{"(ancestors,privilege,READ_META)","(closestReadable,privilege,READ)","(contributors,privilege,READ_META)","(counts,privilege,READ_META)","(homepage,privilege,READ_META)","(space,privilege,READ_META)","(author,privilege,READ_META)","(publishedBy,privilege,READ_META)"}','{}','{application/pdf,application/vnd.ms-excel,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet,application/vnd.oasis.opendocument.spreadsheet,text/csv,text/calendar,application/msword,application/vnd.openxmlformats-officedocument.wordprocessingml.document,application/vnd.oasis.opendocument.text,application/rtf,application/vnd.ms-powerpoint,application/vnd.openxmlformats-officedocument.presentationml.presentation,application/vnd.oasis.opendocument.presentation,application/vnd.ms-powerpoint.presentation.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.slideshow,application/vnd.ms-powerpoint.slideshow.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.template,application/vnd.ms-powerpoint.template.macroEnabled.12,application/vnd.oasis.opendocument.graphics,image/bmp,image/jpg,image/jpeg,image/x-png,image/png,image/gif,image/webp,image/svg+xml,image/avif,image/heic,image/heif}','{}','{}','content_kind',NULL,NULL,NULL),
 (NULL,'document','false','true','true','document',NULL,'false',NULL,'{"handle":"none","boot_node":true,"document_types":{"pdf":{"engine":"wopi","writable":false,"session_actions":{"view":"view_comment"},"extensions_by_mime":{"application/pdf":".pdf"},"signing_entitlement":"space-flag-memo-signing"},"richtext":{"engine":"yjs","writable":true,"multi_user_entitlement":"space-flag-memo-multi-user","signing_entitlement":"space-flag-memo-signing"},"excalidraw":{"engine":"yjs","writable":true,"multi_user_entitlement":"space-flag-whiteboard-multi-user","signing_entitlement":"space-flag-memo-signing"},"office_text":{"engine":"wopi","writable":true,"session_actions":{"edit":"edit","view":"view"},"extensions_by_mime":{"text/plain":".txt","application/msword":".doc","application/vnd.oasis.opendocument.text":".odt","application/vnd.openxmlformats-officedocument.wordprocessingml.document":".docx"},"signing_entitlement":"space-flag-memo-signing"},"office_sheet":{"engine":"wopi","writable":true,"session_actions":{"edit":"edit","view":"view"},"extensions_by_mime":{"text/csv":".csv","application/vnd.ms-excel":".xls","application/vnd.oasis.opendocument.spreadsheet":".ods","application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":".xlsx"},"signing_entitlement":"space-flag-memo-signing"},"office_slides":{"engine":"wopi","writable":true,"session_actions":{"edit":"edit","view":"view"},"extensions_by_mime":{"application/vnd.ms-powerpoint":".ppt","application/vnd.oasis.opendocument.presentation":".odp","application/vnd.openxmlformats-officedocument.presentationml.presentation":".pptx"},"signing_entitlement":"space-flag-memo-signing"},"office_drawing":{"engine":"wopi","writable":false,"session_actions":{"edit":"edit","view":"view"},"extensions_by_mime":{},"signing_entitlement":"space-flag-memo-signing"}},"handle_by_kind":{"pdf":"none","richtext":"minted","excalidraw":"minted","office_text":"none","office_sheet":"none","office_slides":"none","office_drawing":"none"},"initialization":{"receipt":{"name":"document_init_receipt","namespace":"core"},"outcomes":["applied","command_unknown","invalid","fingerprint_conflict","superseded","policy_refused","dependency_retry"],"fingerprint":"blueprints.v1","carrier_roles":["content","version","asset"],"operation_identity":["document_id","expected_version"]},"handle_rename_requires":null,"introduction_entitlement_by_engine":{"wopi":"space-flag-office-documents"},"about_title":{"required":true,"min":3,"max":128},"storage":{"default_bucket":{"max_file_size":15728640}}}','0',NULL,'{}','true',NULL,NULL,'{}','{}',NULL,'{"(,,standalone,CREATE,)","(,,content,UPDATE,)","(,,response_default,UPDATE,)","(,,callout_draft,CREATE_CALLOUT,READ)","(,,template_draft,CREATE,READ)"}',NULL,NULL,('("{""(Node,\\""{Document,Node}\\"",{})"",""(Document,\\""{Document,Node}\\"",{})""}","{""({about})""}","{""({node},Node)""}","{""({ancestors},{ancestors},ancestors,Node,f)"",""({closestReadable},{closestReadable},closestReadable,Node,f)"",""({space},{space},space,Space,f)"",""({homepage},{homepage},homepage,Space,f)""}",,{},"{""(ID,\\""{\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)""}","(t,none,f,{},{})","{""(closestReadable,{closestReadable})"",""(ancestors,{ancestors})"",""(space,{space})"",""(homepage,{homepage})"",""(about,{about})"",""(alt,{alt})"",""(aspectRatio,{aspectRatio})"",""(attestations,{attestations})"",""(attestations.claims,\\""{attestations,claims}\\"")"",""(attestations.expiresAt,\\""{attestations,expiresAt}\\"")"",""(attestations.format,\\""{attestations,format}\\"")"",""(attestations.id,\\""{attestations,id}\\"")"",""(attestations.issuedAt,\\""{attestations,issuedAt}\\"")"",""(attestations.issuer,\\""{attestations,issuer}\\"")"",""(attestations.issuerExternal,\\""{attestations,issuerExternal}\\"")"",""(attestations.kind,\\""{attestations,kind}\\"")"",""(attestations.parent,\\""{attestations,parent}\\"")"",""(attestations.payloadFile,\\""{attestations,payloadFile}\\"")"",""(attestations.payloadFile.createdAt,\\""{attestations,payloadFile,createdAt}\\"")"",""(attestations.payloadFile.id,\\""{attestations,payloadFile,id}\\"")"",""(attestations.payloadFile.mime,\\""{attestations,payloadFile,mime}\\"")"",""(attestations.payloadFile.name,\\""{attestations,payloadFile,name}\\"")"",""(attestations.payloadFile.folder,\\""{attestations,payloadFile,folder}\\"")"",""(attestations.payloadFile.size,\\""{attestations,payloadFile,size}\\"")"",""(attestations.payloadFile.uploadedBy,\\""{attestations,payloadFile,uploadedBy}\\"")"",""(attestations.payloadFile.url,\\""{attestations,payloadFile,url}\\"")"",""(attestations.status,\\""{attestations,status}\\"")"",""(attestations.subject,\\""{attestations,subject}\\"")"",""(attestations.subjectHash,\\""{attestations,subjectHash}\\"")"",""(attestations.verification,\\""{attestations,verification}\\"")"",""(attestations.verifiedAt,\\""{attestations,verifiedAt}\\"")"",""(author,{author})"",""(avatar,{avatar})"",""(avatar.alt,\\""{avatar,alt}\\"")"",""(avatar.aspectRatio,\\""{avatar,aspectRatio}\\"")"",""(avatar.displayName,\\""{avatar,displayName}\\"")"",""(avatar.file,\\""{avatar,file}\\"")"",""(avatar.file.createdAt,\\""{avatar,file,createdAt}\\"")"",""(avatar.file.id,\\""{avatar,file,id}\\"")"",""(avatar.file.mime,\\""{avatar,file,mime}\\"")"",""(avatar.file.name,\\""{avatar,file,name}\\"")"",""(avatar.file.folder,\\""{avatar,file,folder}\\"")"",""(avatar.file.size,\\""{avatar,file,size}\\"")"",""(avatar.file.uploadedBy,\\""{avatar,file,uploadedBy}\\"")"",""(avatar.file.url,\\""{avatar,file,url}\\"")"",""(avatar.owner,\\""{avatar,owner}\\"")"",""(avatar.sortOrder,\\""{avatar,sortOrder}\\"")"",""(banner,{banner})"",""(banner.alt,\\""{banner,alt}\\"")"",""(banner.aspectRatio,\\""{banner,aspectRatio}\\"")"",""(banner.displayName,\\""{banner,displayName}\\"")"",""(banner.file,\\""{banner,file}\\"")"",""(banner.file.createdAt,\\""{banner,file,createdAt}\\"")"",""(banner.file.id,\\""{banner,file,id}\\"")"",""(banner.file.mime,\\""{banner,file,mime}\\"")"",""(banner.file.name,\\""{banner,file,name}\\"")"",""(banner.file.folder,\\""{banner,file,folder}\\"")"",""(banner.file.size,\\""{banner,file,size}\\"")"",""(banner.file.uploadedBy,\\""{banner,file,uploadedBy}\\"")"",""(banner.file.url,\\""{banner,file,url}\\"")"",""(banner.owner,\\""{banner,owner}\\"")"",""(banner.sortOrder,\\""{banner,sortOrder}\\"")"",""(can,{can})"",""(card,{card})"",""(card.alt,\\""{card,alt}\\"")"",""(card.aspectRatio,\\""{card,aspectRatio}\\"")"",""(card.displayName,\\""{card,displayName}\\"")"",""(card.file,\\""{card,file}\\"")"",""(card.file.createdAt,\\""{card,file,createdAt}\\"")"",""(card.file.id,\\""{card,file,id}\\"")"",""(card.file.mime,\\""{card,file,mime}\\"")"",""(card.file.name,\\""{card,file,name}\\"")"",""(card.file.folder,\\""{card,file,folder}\\"")"",""(card.file.size,\\""{card,file,size}\\"")"",""(card.file.uploadedBy,\\""{card,file,uploadedBy}\\"")"",""(card.file.url,\\""{card,file,url}\\"")"",""(card.owner,\\""{card,owner}\\"")"",""(card.sortOrder,\\""{card,sortOrder}\\"")"",""(claims,{claims})"",""(contentFile,{contentFile})"",""(contentFile.createdAt,\\""{contentFile,createdAt}\\"")"",""(contentFile.id,\\""{contentFile,id}\\"")"",""(contentFile.mime,\\""{contentFile,mime}\\"")"",""(contentFile.name,\\""{contentFile,name}\\"")"",""(contentFile.folder,\\""{contentFile,folder}\\"")"",""(contentFile.size,\\""{contentFile,size}\\"")"",""(contentFile.uploadedBy,\\""{contentFile,uploadedBy}\\"")"",""(contentFile.url,\\""{contentFile,url}\\"")"",""(contentVersion,{contentVersion})"",""(createdAt,{createdAt})"",""(delete,{delete})"",""(description,{description})"",""(displayName,{displayName})"",""(docType,{docType})"",""(draftExpiresAt,{draftExpiresAt})"",""(editDeniedReason,{editDeniedReason})"",""(engine,{engine})"",""(entityType,{entityType})"",""(expiresAt,{expiresAt})"",""(facets,{facets})"",""(facets.name,\\""{facets,name}\\"")"",""(facets.namespace,\\""{facets,namespace}\\"")"",""(facets.value,\\""{facets,value}\\"")"",""(file,{file})"",""(format,{format})"",""(id,{id})"",""(issuedAt,{issuedAt})"",""(issuer,{issuer})"",""(issuerExternal,{issuerExternal})"",""(kind,{kind})"",""(location,{location})"",""(mime,{mime})"",""(name,{name})"",""(namespace,{namespace})"",""(owner,{owner})"",""(parent,{parent})"",""(payloadFile,{payloadFile})"",""(preview,{preview})"",""(preview.createdAt,\\""{preview,createdAt}\\"")"",""(preview.id,\\""{preview,id}\\"")"",""(preview.mime,\\""{preview,mime}\\"")"",""(preview.name,\\""{preview,name}\\"")"",""(preview.folder,\\""{preview,folder}\\"")"",""(preview.size,\\""{preview,size}\\"")"",""(preview.uploadedBy,\\""{preview,uploadedBy}\\"")"",""(preview.url,\\""{preview,url}\\"")"",""(privileges,{privileges})"",""(folder,{folder})"",""(role,{role})"",""(room,{room})"",""(saveServiceAvailable,{saveServiceAvailable})"",""(size,{size})"",""(sortOrder,{sortOrder})"",""(status,{status})"",""(subject,{subject})"",""(subjectHash,{subjectHash})"",""(tagline,{tagline})"",""(updatePolicy,{updatePolicy})"",""(updatedAt,{updatedAt})"",""(uploadedBy,{uploadedBy})"",""(url,{url})"",""(value,{value})"",""(verification,{verification})"",""(verifiedAt,{verifiedAt})"",""(versions,{versions})"",""(versions.alt,\\""{versions,alt}\\"")"",""(versions.aspectRatio,\\""{versions,aspectRatio}\\"")"",""(versions.displayName,\\""{versions,displayName}\\"")"",""(versions.file,\\""{versions,file}\\"")"",""(versions.file.createdAt,\\""{versions,file,createdAt}\\"")"",""(versions.file.id,\\""{versions,file,id}\\"")"",""(versions.file.mime,\\""{versions,file,mime}\\"")"",""(versions.file.name,\\""{versions,file,name}\\"")"",""(versions.file.folder,\\""{versions,file,folder}\\"")"",""(versions.file.size,\\""{versions,file,size}\\"")"",""(versions.file.uploadedBy,\\""{versions,file,uploadedBy}\\"")"",""(versions.file.url,\\""{versions,file,url}\\"")"",""(versions.owner,\\""{versions,owner}\\"")"",""(versions.sortOrder,\\""{versions,sortOrder}\\"")""}",{},{},"{""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='tags')::text||',{tags},{Tags},choice_set)""}",)')::public.authz_read_projection,NULL,'{"(ancestors,READ_META)","(closestReadable,READ_META)","(homepage,READ_META)","(space,READ_META)"}','{}',NULL,'{"(ancestors,privilege,READ_META)","(closestReadable,privilege,READ)","(homepage,privilege,READ_META)","(space,privilege,READ_META)"}','{}','{application/pdf,application/vnd.ms-excel,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet,application/vnd.oasis.opendocument.spreadsheet,text/csv,text/calendar,application/msword,application/vnd.openxmlformats-officedocument.wordprocessingml.document,application/vnd.oasis.opendocument.text,application/rtf,application/vnd.ms-powerpoint,application/vnd.openxmlformats-officedocument.presentationml.presentation,application/vnd.oasis.opendocument.presentation,application/vnd.ms-powerpoint.presentation.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.slideshow,application/vnd.ms-powerpoint.slideshow.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.template,application/vnd.ms-powerpoint.template.macroEnabled.12,application/vnd.oasis.opendocument.graphics,image/bmp,image/jpg,image/jpeg,image/x-png,image/png,image/gif,image/webp,image/svg+xml,image/avif,image/heic,image/heif}','{}','{}','doc_type',NULL,NULL,NULL),
 (NULL,'room','false','false','false','room',NULL,'false',NULL,'{"handle":"none","about_title":{"max":128,"min":3,"required":false},"storage":{"default_bucket":{"max_file_size":52428800}}}','0',NULL,'{}','true',NULL,NULL,'{}','{}',NULL,'{"(direct,messaging,,CREATE,)","(group,messaging,,CREATE,)"}',NULL,NULL,'("{""(Node,\\""{Room,Node}\\"",{})"",""(Room,\\""{Room,Node}\\"",{})""}","{""({can})""}","{""({node},Node)""}","{""({ancestors},{ancestors},ancestors,Node,f)"",""({closestReadable},{closestReadable},closestReadable,Node,f)"",""({space},{space},space,Space,f)"",""({homepage},{homepage},homepage,InnovationHub,f)""}",{can},{},"{""(ID,\\""{\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)""}","(f,none,f,{},{})","{""(closestReadable,{closestReadable})"",""(ancestors,{ancestors})"",""(space,{space})"",""(homepage,{homepage})"",""(can,{can})"",""(entityType,{entityType})"",""(id,{id})"",""(kind,{kind})"",""(lastMessageAt,{lastMessageAt})"",""(messageCount,{messageCount})""}",{},{},{},)','{"(,createMessage,,\"{\"\"(self,CREATE_MESSAGE)\"\"}\",\"{Node,Room}\")","(,react,,\"{\"\"(self,CREATE_MESSAGE_REACTION)\"\"}\",\"{Node,Room}\")","(,deleteAny,,\"{\"\"(self,DELETE)\"\"}\",\"{Node,Room}\")"}','{"(ancestors,READ_META)","(closestReadable,READ_META)","(homepage,READ_META)","(space,READ_META)"}','{}',NULL,'{"(ancestors,privilege,READ_META)","(closestReadable,privilege,READ)","(homepage,privilege,READ_META)","(space,privilege,READ_META)"}','{}','{image/bmp,image/jpg,image/jpeg,image/x-png,image/png,image/gif,image/webp,image/avif,image/heic,image/heif,video/mp4,video/webm,video/ogg,video/quicktime,audio/mpeg,audio/ogg,audio/wav,audio/webm,audio/aac,audio/flac,application/pdf,application/vnd.ms-excel,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet,application/vnd.oasis.opendocument.spreadsheet,text/csv,text/calendar,application/msword,application/vnd.openxmlformats-officedocument.wordprocessingml.document,application/vnd.oasis.opendocument.text,application/rtf,application/vnd.ms-powerpoint,application/vnd.openxmlformats-officedocument.presentationml.presentation,application/vnd.oasis.opendocument.presentation,application/vnd.ms-powerpoint.presentation.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.slideshow,application/vnd.ms-powerpoint.slideshow.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.template,application/vnd.ms-powerpoint.template.macroEnabled.12,application/vnd.oasis.opendocument.graphics}','{}','{}','kind',NULL,NULL,NULL),
 (NULL,'messaging','false','false','false',NULL,NULL,'false',NULL,'{"handle":"none"}','0',NULL,'{}','true',NULL,NULL,'{}','{}',NULL,'{}',NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,'{}','{}','{}','{}',NULL,NULL,NULL,NULL),
 (NULL,'ai_server','false','false','false',NULL,NULL,'false',NULL,'{"handle":"none"}','0',NULL,'{}','true',NULL,NULL,'{}','{}',NULL,'{}',NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,'{}','{}','{}','{}',NULL,NULL,NULL,NULL),
 (NULL,'licensing','false','false','false',NULL,NULL,'false',NULL,'{"handle":"none"}','0',NULL,'{}','true',NULL,NULL,'{}','{}',NULL,'{}',NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,'{}','{}','{}','{}',NULL,NULL,NULL,NULL),
 (NULL,'tombstones','false','false','false',NULL,NULL,'false',NULL,'{"handle":"none"}','0',NULL,'{}','true',NULL,NULL,'{}','{}',NULL,'{}',NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,'{}','{}','{}','{}',NULL,NULL,NULL,NULL),
 (NULL,'template','false','false','true','template','1','false',NULL,'{"handle":"minted","boot_node":true,"about_title":{"max":128,"min":3,"required":true},"handle_rename_requires":null,"storage":{"default_bucket":{"max_file_size":15728640}}}','0',NULL,'{}','true',NULL,NULL,'{}','{}',NULL,'{"(,space,,CREATE,)","(,innovation_pack,,CREATE,)","(,platform,,CREATE,)","(,,library_import,CREATE,READ)","(,,content_capture,CREATE,UPDATE)"}',NULL,NULL,('("{""(Node,\\""{Template,Node}\\"",{})"",""(Template,\\""{Template,Node}\\"",{})""}","{""({about})""}","{""({node},Node)""}","{""({ancestors},{ancestors},ancestors,Node,f)"",""({closestReadable},{closestReadable},closestReadable,Node,f)"",""({space},{space},space,Space,f)"",""({homepage},{homepage},homepage,Space,f)""}",,{},"{""(ID,\\""{\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)""}","(t,minted,f,{},{})","{""(closestReadable,{closestReadable})"",""(ancestors,{ancestors})"",""(space,{space})"",""(homepage,{homepage})"",""(about,{about})"",""(alt,{alt})"",""(aspectRatio,{aspectRatio})"",""(avatar,{avatar})"",""(avatar.alt,\\""{avatar,alt}\\"")"",""(avatar.aspectRatio,\\""{avatar,aspectRatio}\\"")"",""(avatar.displayName,\\""{avatar,displayName}\\"")"",""(avatar.file,\\""{avatar,file}\\"")"",""(avatar.file.createdAt,\\""{avatar,file,createdAt}\\"")"",""(avatar.file.id,\\""{avatar,file,id}\\"")"",""(avatar.file.mime,\\""{avatar,file,mime}\\"")"",""(avatar.file.name,\\""{avatar,file,name}\\"")"",""(avatar.file.folder,\\""{avatar,file,folder}\\"")"",""(avatar.file.size,\\""{avatar,file,size}\\"")"",""(avatar.file.uploadedBy,\\""{avatar,file,uploadedBy}\\"")"",""(avatar.file.url,\\""{avatar,file,url}\\"")"",""(avatar.owner,\\""{avatar,owner}\\"")"",""(avatar.sortOrder,\\""{avatar,sortOrder}\\"")"",""(banner,{banner})"",""(banner.alt,\\""{banner,alt}\\"")"",""(banner.aspectRatio,\\""{banner,aspectRatio}\\"")"",""(banner.displayName,\\""{banner,displayName}\\"")"",""(banner.file,\\""{banner,file}\\"")"",""(banner.file.createdAt,\\""{banner,file,createdAt}\\"")"",""(banner.file.id,\\""{banner,file,id}\\"")"",""(banner.file.mime,\\""{banner,file,mime}\\"")"",""(banner.file.name,\\""{banner,file,name}\\"")"",""(banner.file.folder,\\""{banner,file,folder}\\"")"",""(banner.file.size,\\""{banner,file,size}\\"")"",""(banner.file.uploadedBy,\\""{banner,file,uploadedBy}\\"")"",""(banner.file.url,\\""{banner,file,url}\\"")"",""(banner.owner,\\""{banner,owner}\\"")"",""(banner.sortOrder,\\""{banner,sortOrder}\\"")"",""(body,{body})"",""(can,{can})"",""(capturedAt,{capturedAt})"",""(card,{card})"",""(card.alt,\\""{card,alt}\\"")"",""(card.aspectRatio,\\""{card,aspectRatio}\\"")"",""(card.displayName,\\""{card,displayName}\\"")"",""(card.file,\\""{card,file}\\"")"",""(card.file.createdAt,\\""{card,file,createdAt}\\"")"",""(card.file.id,\\""{card,file,id}\\"")"",""(card.file.mime,\\""{card,file,mime}\\"")"",""(card.file.name,\\""{card,file,name}\\"")"",""(card.file.folder,\\""{card,file,folder}\\"")"",""(card.file.size,\\""{card,file,size}\\"")"",""(card.file.uploadedBy,\\""{card,file,uploadedBy}\\"")"",""(card.file.url,\\""{card,file,url}\\"")"",""(card.owner,\\""{card,owner}\\"")"",""(card.sortOrder,\\""{card,sortOrder}\\"")"",""(createdAt,{createdAt})"",""(delete,{delete})"",""(description,{description})"",""(displayName,{displayName})"",""(documents,{documents})"",""(entityType,{entityType})"",""(facets,{facets})"",""(facets.name,\\""{facets,name}\\"")"",""(facets.namespace,\\""{facets,namespace}\\"")"",""(facets.value,\\""{facets,value}\\"")"",""(file,{file})"",""(handle,{handle})"",""(id,{id})"",""(kind,{kind})"",""(location,{location})"",""(mime,{mime})"",""(name,{name})"",""(namespace,{namespace})"",""(owner,{owner})"",""(privileges,{privileges})"",""(provider,{provider})"",""(ready,{ready})"",""(folder,{folder})"",""(role,{role})"",""(scope,{scope})"",""(settings,{settings})"",""(size,{size})"",""(sortOrder,{sortOrder})"",""(source,{source})"",""(tagline,{tagline})"",""(tags,{tags})"",""(update,{update})"",""(uploadedBy,{uploadedBy})"",""(url,{url})"",""(value,{value})""}",{},{},"{""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='tags')::text||',{tags},{Tags},choice_set)""}",)')::public.authz_read_projection,'{"(,read,{READ},,{Node})","(,update,{UPDATE},,{Node})","(,delete,{DELETE},,{Node})","(,use,{READ},,{Node})"}','{"(ancestors,READ_META)","(closestReadable,READ_META)","(homepage,READ_META)","(space,READ_META)"}','{}',NULL,'{"(ancestors,privilege,READ_META)","(closestReadable,privilege,READ)","(homepage,privilege,READ_META)","(space,privilege,READ_META)"}','{}','{application/pdf,application/vnd.ms-excel,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet,application/vnd.oasis.opendocument.spreadsheet,text/csv,text/calendar,application/msword,application/vnd.openxmlformats-officedocument.wordprocessingml.document,application/vnd.oasis.opendocument.text,application/rtf,application/vnd.ms-powerpoint,application/vnd.openxmlformats-officedocument.presentationml.presentation,application/vnd.oasis.opendocument.presentation,application/vnd.ms-powerpoint.presentation.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.slideshow,application/vnd.ms-powerpoint.slideshow.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.template,application/vnd.ms-powerpoint.template.macroEnabled.12,application/vnd.oasis.opendocument.graphics,image/bmp,image/jpg,image/jpeg,image/x-png,image/png,image/gif,image/webp,image/svg+xml,image/avif,image/heic,image/heif}','{}','{}','kind',NULL,NULL,NULL),
 (NULL,'tombstone','false','false','false',NULL,NULL,'false',NULL,'{"handle":"none"}','0',NULL,'{}','true',NULL,NULL,'{}','{}','{}','{}',NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,'{}','{}','{}','{}',NULL,NULL,NULL,NULL),
 ('{"(state,membership_application,membership_request:application,)","(state,membership_invitation,membership_request:invitation,)","(state,membership_offer,membership_request:offer,)","(state,platform_invitation,membership_request:platform_invitation,)"}','membership_request','false','false','false','membership_request',NULL,'false',NULL,'{"handle":"none"}','0','{}','{}','false',NULL,NULL,'{}','{}',NULL,'{}',NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,'{}','{}','{}','{}','kind',NULL,NULL,NULL),
 (NULL,'innovation_pack','false','false','true','innovation_pack',NULL,'false',NULL,'{"handle":"minted","boot_node":true,"about_title":{"required":true,"min":3,"max":128},"handle_rename_requires":null,"entitlement":{"pack":["account-innovation-pack"]},"creation_defaults":{"listed":true,"discovery_scope":"own_organization"},"field_writes":{"listed":{"privilege":"UPDATE"},"discovery_scope":{"privilege":"UPDATE"}},"storage":{"default_bucket":{"max_file_size":15728640}}}','0',NULL,'{}','false',NULL,NULL,'{}','{}',NULL,'{"(,account,,CREATE_INNOVATION_PACK,)"}','PLATFORM_LIST_INNOVATION_PACKS',NULL,('("{""(Node,\\""{InnovationPack,Node}\\"",{})"",""(InnovationPack,\\""{InnovationPack,Node}\\"",{})""}","{""({about})"",""({can})""}","{""({node},Node)""}","{""({ancestors},{ancestors},ancestors,Node,f)"",""({closestReadable},{closestReadable},closestReadable,Node,f)"",""({space},{space},space,Space,f)"",""({homepage},{homepage},homepage,InnovationHub,f)""}",{can},{},"{""(ID,\\""{\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)""}","(t,minted,f,{},{})","{""(closestReadable,{closestReadable})"",""(ancestors,{ancestors})"",""(space,{space})"",""(homepage,{homepage})"",""(about,{about})"",""(alt,{alt})"",""(aspectRatio,{aspectRatio})"",""(avatar,{avatar})"",""(avatar.alt,\\""{avatar,alt}\\"")"",""(avatar.aspectRatio,\\""{avatar,aspectRatio}\\"")"",""(avatar.displayName,\\""{avatar,displayName}\\"")"",""(avatar.file,\\""{avatar,file}\\"")"",""(avatar.file.createdAt,\\""{avatar,file,createdAt}\\"")"",""(avatar.file.id,\\""{avatar,file,id}\\"")"",""(avatar.file.mime,\\""{avatar,file,mime}\\"")"",""(avatar.file.name,\\""{avatar,file,name}\\"")"",""(avatar.file.folder,\\""{avatar,file,folder}\\"")"",""(avatar.file.size,\\""{avatar,file,size}\\"")"",""(avatar.file.uploadedBy,\\""{avatar,file,uploadedBy}\\"")"",""(avatar.file.url,\\""{avatar,file,url}\\"")"",""(avatar.owner,\\""{avatar,owner}\\"")"",""(avatar.sortOrder,\\""{avatar,sortOrder}\\"")"",""(banner,{banner})"",""(banner.alt,\\""{banner,alt}\\"")"",""(banner.aspectRatio,\\""{banner,aspectRatio}\\"")"",""(banner.displayName,\\""{banner,displayName}\\"")"",""(banner.file,\\""{banner,file}\\"")"",""(banner.file.createdAt,\\""{banner,file,createdAt}\\"")"",""(banner.file.id,\\""{banner,file,id}\\"")"",""(banner.file.mime,\\""{banner,file,mime}\\"")"",""(banner.file.name,\\""{banner,file,name}\\"")"",""(banner.file.folder,\\""{banner,file,folder}\\"")"",""(banner.file.size,\\""{banner,file,size}\\"")"",""(banner.file.uploadedBy,\\""{banner,file,uploadedBy}\\"")"",""(banner.file.url,\\""{banner,file,url}\\"")"",""(banner.owner,\\""{banner,owner}\\"")"",""(banner.sortOrder,\\""{banner,sortOrder}\\"")"",""(can,{can})"",""(card,{card})"",""(card.alt,\\""{card,alt}\\"")"",""(card.aspectRatio,\\""{card,aspectRatio}\\"")"",""(card.displayName,\\""{card,displayName}\\"")"",""(card.file,\\""{card,file}\\"")"",""(card.file.createdAt,\\""{card,file,createdAt}\\"")"",""(card.file.id,\\""{card,file,id}\\"")"",""(card.file.mime,\\""{card,file,mime}\\"")"",""(card.file.name,\\""{card,file,name}\\"")"",""(card.file.folder,\\""{card,file,folder}\\"")"",""(card.file.size,\\""{card,file,size}\\"")"",""(card.file.uploadedBy,\\""{card,file,uploadedBy}\\"")"",""(card.file.url,\\""{card,file,url}\\"")"",""(card.owner,\\""{card,owner}\\"")"",""(card.sortOrder,\\""{card,sortOrder}\\"")"",""(createdAt,{createdAt})"",""(delete,{delete})"",""(description,{description})"",""(displayName,{displayName})"",""(entityType,{entityType})"",""(facets,{facets})"",""(facets.name,\\""{facets,name}\\"")"",""(facets.namespace,\\""{facets,namespace}\\"")"",""(facets.value,\\""{facets,value}\\"")"",""(file,{file})"",""(handle,{handle})"",""(host,{host})"",""(id,{id})"",""(links,{links})"",""(links.description,\\""{links,description}\\"")"",""(links.file,\\""{links,file}\\"")"",""(links.file.createdAt,\\""{links,file,createdAt}\\"")"",""(links.file.id,\\""{links,file,id}\\"")"",""(links.file.mime,\\""{links,file,mime}\\"")"",""(links.file.name,\\""{links,file,name}\\"")"",""(links.file.folder,\\""{links,file,folder}\\"")"",""(links.file.size,\\""{links,file,size}\\"")"",""(links.file.uploadedBy,\\""{links,file,uploadedBy}\\"")"",""(links.file.url,\\""{links,file,url}\\"")"",""(links.id,\\""{links,id}\\"")"",""(links.role,\\""{links,role}\\"")"",""(links.sortOrder,\\""{links,sortOrder}\\"")"",""(links.title,\\""{links,title}\\"")"",""(links.uri,\\""{links,uri}\\"")"",""(listed,{listed})"",""(location,{location})"",""(mime,{mime})"",""(name,{name})"",""(namespace,{namespace})"",""(owner,{owner})"",""(privileges,{privileges})"",""(folder,{folder})"",""(role,{role})"",""(searchVisibility,{searchVisibility})"",""(size,{size})"",""(sortOrder,{sortOrder})"",""(tagline,{tagline})"",""(tags,{tags})"",""(templateCount,{templateCount})"",""(title,{title})"",""(update,{update})"",""(updatedAt,{updatedAt})"",""(uploadedBy,{uploadedBy})"",""(uri,{uri})"",""(url,{url})"",""(value,{value})""}",{},{},"{""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='tags')::text||',{tags},{Tags},choice_set)""}",)')::public.authz_read_projection,'{"(,update,{UPDATE},,{Node})","(,delete,{DELETE},,{Node})"}','{"(ancestors,READ_META)","(closestReadable,READ_META)","(homepage,READ_META)","(links,READ)","(space,READ_META)","(promote,PLATFORM_PROMOTE_MANAGE)"}','{about,displayName}','{promote}','{"(ancestors,privilege,READ_META)","(closestReadable,privilege,READ)","(homepage,privilege,READ_META)","(space,privilege,READ_META)"}','{}','{application/pdf,application/vnd.ms-excel,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet,application/vnd.oasis.opendocument.spreadsheet,text/csv,text/calendar,application/msword,application/vnd.openxmlformats-officedocument.wordprocessingml.document,application/vnd.oasis.opendocument.text,application/rtf,application/vnd.ms-powerpoint,application/vnd.openxmlformats-officedocument.presentationml.presentation,application/vnd.oasis.opendocument.presentation,application/vnd.ms-powerpoint.presentation.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.slideshow,application/vnd.ms-powerpoint.slideshow.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.template,application/vnd.ms-powerpoint.template.macroEnabled.12,application/vnd.oasis.opendocument.graphics,image/bmp,image/jpg,image/jpeg,image/x-png,image/png,image/gif,image/webp,image/svg+xml,image/avif,image/heic,image/heif}','{}','{}',NULL,NULL,NULL,NULL),
 (NULL,'innovation_hub','false','false','true','innovation_hub',NULL,'false',NULL,'{"handle":"minted","boot_node":true,"about_title":{"required":true,"min":3,"max":128},"handle_rename_requires":null,"entitlement":{"homepage":["account-innovation-hub"]},"creation_defaults":{"listed":true,"discovery_scope":"own_organization"},"field_writes":{"listed":{"privilege":"UPDATE"},"discovery_scope":{"privilege":"UPDATE"}},"curated":{"roles":["item"],"target_types":["space","innovation_pack","virtual_contributor"],"privilege":"READ"},"reference_roles":{"item":{"target_types":["*"],"privileges":{"read":"READ_META","write":"UPDATE"}}},"storage":{"default_bucket":{"max_file_size":15728640}}}','0',NULL,'{}','false',NULL,NULL,'{}','{}',NULL,'{"(,account,,CREATE_INNOVATION_HUB,)"}','PLATFORM_LIST_INNOVATION_HUBS',NULL,('("{""(Node,\\""{InnovationHub,Node}\\"",{})"",""(InnovationHub,\\""{InnovationHub,Node}\\"",{})""}","{""({about})"",""({can})""}","{""({node},Node)""}","{""({ancestors},{ancestors},ancestors,Node,f)"",""({closestReadable},{closestReadable},closestReadable,Node,f)"",""({space},{space},space,Space,f)"",""({homepage},{homepage},homepage,InnovationHub,f)""}",{can},{},"{""(ID,\\""{\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)""}","(t,minted,f,{},{})","{""(closestReadable,{closestReadable})"",""(ancestors,{ancestors})"",""(space,{space})"",""(homepage,{homepage})"",""(about,{about})"",""(alt,{alt})"",""(aspectRatio,{aspectRatio})"",""(avatar,{avatar})"",""(avatar.alt,\\""{avatar,alt}\\"")"",""(avatar.aspectRatio,\\""{avatar,aspectRatio}\\"")"",""(avatar.displayName,\\""{avatar,displayName}\\"")"",""(avatar.file,\\""{avatar,file}\\"")"",""(avatar.file.createdAt,\\""{avatar,file,createdAt}\\"")"",""(avatar.file.id,\\""{avatar,file,id}\\"")"",""(avatar.file.mime,\\""{avatar,file,mime}\\"")"",""(avatar.file.name,\\""{avatar,file,name}\\"")"",""(avatar.file.folder,\\""{avatar,file,folder}\\"")"",""(avatar.file.size,\\""{avatar,file,size}\\"")"",""(avatar.file.uploadedBy,\\""{avatar,file,uploadedBy}\\"")"",""(avatar.file.url,\\""{avatar,file,url}\\"")"",""(avatar.owner,\\""{avatar,owner}\\"")"",""(avatar.sortOrder,\\""{avatar,sortOrder}\\"")"",""(banner,{banner})"",""(banner.alt,\\""{banner,alt}\\"")"",""(banner.aspectRatio,\\""{banner,aspectRatio}\\"")"",""(banner.displayName,\\""{banner,displayName}\\"")"",""(banner.file,\\""{banner,file}\\"")"",""(banner.file.createdAt,\\""{banner,file,createdAt}\\"")"",""(banner.file.id,\\""{banner,file,id}\\"")"",""(banner.file.mime,\\""{banner,file,mime}\\"")"",""(banner.file.name,\\""{banner,file,name}\\"")"",""(banner.file.folder,\\""{banner,file,folder}\\"")"",""(banner.file.size,\\""{banner,file,size}\\"")"",""(banner.file.uploadedBy,\\""{banner,file,uploadedBy}\\"")"",""(banner.file.url,\\""{banner,file,url}\\"")"",""(banner.owner,\\""{banner,owner}\\"")"",""(banner.sortOrder,\\""{banner,sortOrder}\\"")"",""(can,{can})"",""(card,{card})"",""(card.alt,\\""{card,alt}\\"")"",""(card.aspectRatio,\\""{card,aspectRatio}\\"")"",""(card.displayName,\\""{card,displayName}\\"")"",""(card.file,\\""{card,file}\\"")"",""(card.file.createdAt,\\""{card,file,createdAt}\\"")"",""(card.file.id,\\""{card,file,id}\\"")"",""(card.file.mime,\\""{card,file,mime}\\"")"",""(card.file.name,\\""{card,file,name}\\"")"",""(card.file.folder,\\""{card,file,folder}\\"")"",""(card.file.size,\\""{card,file,size}\\"")"",""(card.file.uploadedBy,\\""{card,file,uploadedBy}\\"")"",""(card.file.url,\\""{card,file,url}\\"")"",""(card.owner,\\""{card,owner}\\"")"",""(card.sortOrder,\\""{card,sortOrder}\\"")"",""(createdAt,{createdAt})"",""(curated,{curated})"",""(curated.node,\\""{curated,node}\\"")"",""(curated.sortOrder,\\""{curated,sortOrder}\\"")"",""(delete,{delete})"",""(description,{description})"",""(displayName,{displayName})"",""(entityType,{entityType})"",""(facets,{facets})"",""(facets.name,\\""{facets,name}\\"")"",""(facets.namespace,\\""{facets,namespace}\\"")"",""(facets.value,\\""{facets,value}\\"")"",""(file,{file})"",""(handle,{handle})"",""(host,{host})"",""(id,{id})"",""(links,{links})"",""(links.description,\\""{links,description}\\"")"",""(links.file,\\""{links,file}\\"")"",""(links.file.createdAt,\\""{links,file,createdAt}\\"")"",""(links.file.id,\\""{links,file,id}\\"")"",""(links.file.mime,\\""{links,file,mime}\\"")"",""(links.file.name,\\""{links,file,name}\\"")"",""(links.file.folder,\\""{links,file,folder}\\"")"",""(links.file.size,\\""{links,file,size}\\"")"",""(links.file.uploadedBy,\\""{links,file,uploadedBy}\\"")"",""(links.file.url,\\""{links,file,url}\\"")"",""(links.id,\\""{links,id}\\"")"",""(links.role,\\""{links,role}\\"")"",""(links.sortOrder,\\""{links,sortOrder}\\"")"",""(links.title,\\""{links,title}\\"")"",""(links.uri,\\""{links,uri}\\"")"",""(listed,{listed})"",""(location,{location})"",""(mime,{mime})"",""(mode,{mode})"",""(name,{name})"",""(namespace,{namespace})"",""(node,{node})"",""(owner,{owner})"",""(privileges,{privileges})"",""(folder,{folder})"",""(role,{role})"",""(searchVisibility,{searchVisibility})"",""(selection,{selection})"",""(selection.mode,\\""{selection,mode}\\"")"",""(selection.statusFilter,\\""{selection,statusFilter}\\"")"",""(size,{size})"",""(sortOrder,{sortOrder})"",""(statusFilter,{statusFilter})"",""(subdomain,{subdomain})"",""(tagline,{tagline})"",""(tags,{tags})"",""(title,{title})"",""(update,{update})"",""(updatedAt,{updatedAt})"",""(uploadedBy,{uploadedBy})"",""(uri,{uri})"",""(url,{url})"",""(value,{value})""}",{},{},"{""('||(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='tags')::text||',{tags},{Tags},choice_set)""}",)')::public.authz_read_projection,'{"(,update,{UPDATE},,{Node})","(,delete,{DELETE},,{Node})"}','{"(ancestors,READ_META)","(closestReadable,READ_META)","(homepage,READ_META)","(links,READ)","(space,READ_META)"}','{about,displayName}',NULL,'{"(ancestors,privilege,READ_META)","(closestReadable,privilege,READ)","(homepage,privilege,READ_META)","(space,privilege,READ_META)"}','{}','{application/pdf,application/vnd.ms-excel,application/vnd.openxmlformats-officedocument.spreadsheetml.sheet,application/vnd.oasis.opendocument.spreadsheet,text/csv,text/calendar,application/msword,application/vnd.openxmlformats-officedocument.wordprocessingml.document,application/vnd.oasis.opendocument.text,application/rtf,application/vnd.ms-powerpoint,application/vnd.openxmlformats-officedocument.presentationml.presentation,application/vnd.oasis.opendocument.presentation,application/vnd.ms-powerpoint.presentation.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.slideshow,application/vnd.ms-powerpoint.slideshow.macroEnabled.12,application/vnd.openxmlformats-officedocument.presentationml.template,application/vnd.ms-powerpoint.template.macroEnabled.12,application/vnd.oasis.opendocument.graphics,image/bmp,image/jpg,image/jpeg,image/x-png,image/png,image/gif,image/webp,image/svg+xml,image/avif,image/heic,image/heif}','{}','{}',NULL,NULL,NULL,NULL),
 (NULL,'forum','false','false','true',NULL,NULL,'false',NULL,'{"handle":"none","boot_node":true,"about_title":{"required":true,"min":1,"max":128},"messaging":{"matrix_space":true}}','0',NULL,'{}','false',NULL,NULL,'{}','{}',NULL,'{}',NULL,NULL,'("{""(Node,\\""{Forum,Node}\\"",{})"",""(Forum,\\""{Forum,Node}\\"",{})""}","{""({can})""}","{""({node},Node)""}","{""({ancestors},{ancestors},ancestors,Node,f)"",""({closestReadable},{closestReadable},closestReadable,Node,f)"",""({space},{space},space,Space,f)"",""({homepage},{homepage},homepage,InnovationHub,f)""}",{can},{},"{""(ID,\\""{\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)""}","(t,none,f,{},{})","{""(closestReadable,{closestReadable})"",""(ancestors,{ancestors})"",""(space,{space})"",""(homepage,{homepage})"",""(can,{can})"",""(categories,{categories})"",""(entityType,{entityType})"",""(id,{id})"",""(privileges,{privileges})""}",{},{},{},)',NULL,NULL,'{}',NULL,NULL,'{}','{}','{}','{}',NULL,NULL,NULL,NULL),
 (NULL,'forum_category','false','false','true',NULL,NULL,'false',NULL,'{"handle":"minted","boot_node":true,"about_title":{"required":true,"min":1,"max":128},"handle_rename_requires":null,"messaging":{"matrix_space":true}}','0',NULL,'{}','false',NULL,NULL,'{}','{}',NULL,'{}',NULL,NULL,'("{""(Node,\\""{ForumCategory,Node}\\"",{})"",""(ForumCategory,\\""{ForumCategory,Node}\\"",{})""}","{""({can})""}","{""({node},Node)""}","{""({ancestors},{ancestors},ancestors,Node,f)"",""({closestReadable},{closestReadable},closestReadable,Node,f)"",""({space},{space},space,Space,f)"",""({homepage},{homepage},homepage,InnovationHub,f)""}",{can},{},"{""(ID,\\""{\\""\\""({id})\\""\\""}\\"",t,t,t,t,t,t)""}","(t,minted,f,{},{})","{""(closestReadable,{closestReadable})"",""(ancestors,{ancestors})"",""(space,{space})"",""(homepage,{homepage})"",""(can,{can})"",""(entityType,{entityType})"",""(handle,{handle})"",""(id,{id})"",""(posts,{posts})"",""(privileges,{privileges})""}",{},{},{},)',NULL,NULL,'{}',NULL,NULL,'{}','{}','{}','{}',NULL,NULL,NULL,NULL),
 (NULL,'ai_persona','false','false','false','ai_persona',NULL,'false',NULL,'{"handle":"none"}','0',NULL,'{}','true',NULL,NULL,'{}','{}',NULL,'{}',NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,'{}','{}','{}','{}',NULL,NULL,NULL,NULL)
 RETURNING 1)
INSERT INTO public.credential_allowed_role (resource_type,role,actor_type,entry_modes,grant_privilege,revoke_privilege,min_holders,max_holders,count_scope,acts_for,principal_roles,parent_types,blocked_settings,options,requires_entry_role,requires_same_role_in_parent,invitation_capacity_outcome,holder_floor,invitation_target_binding,direct_grant_new_holder,holders_read_privilege) VALUES
 ('account','admin','(exact,user)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('account','owner','(exact,organization)','{}','GRANT','GRANT','1','1','role','false','{admin,owner}',NULL,'{}','{}',NULL,'false',NULL,'deferred_parent','none','never',NULL),
 ('account','owner','(exact,user)','{}','GRANT','GRANT','1','1','role','false','{}',NULL,'{}','{}',NULL,'false',NULL,'deferred_parent','none','never',NULL),
 ('document','guest-contributor','(exact,guest)','{invite}','PUBLIC_SHARE','PUBLIC_SHARE',NULL,NULL,'actor_type','false','{}',NULL,'{document_draft}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('document','guest-viewer','(exact,guest)','{invite}','PUBLIC_SHARE','PUBLIC_SHARE',NULL,NULL,'actor_type','false','{}',NULL,'{document_draft}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('organization','admin','(exact,user)','{invite}','PLATFORM_SUPPORT_ORG_MEMBERSHIP','PLATFORM_SUPPORT_ORG_MEMBERSHIP',NULL,'6','actor_type','true','{}',NULL,'{}','{}','associate','false','EXTRA_ROLE_LIMIT_REACHED','immediate','none','never',NULL),
 ('organization','associate','(exact,user)','{apply,invite}','ASSIGN','PLATFORM_SUPPORT_ORG_MEMBERSHIP',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false','EXTRA_ROLE_LIMIT_REACHED','immediate','none','never',NULL),
 ('organization','owner','(exact,user)','{invite}','PLATFORM_SUPPORT_ORG_MEMBERSHIP','PLATFORM_SUPPORT_ORG_MEMBERSHIP','1','3','actor_type','true','{}',NULL,'{}','{}','associate','false','EXTRA_ROLE_LIMIT_REACHED','immediate','none','never',NULL),
 ('platform','audit-reader','(exact,service_actor)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','audit-reader','(exact,user)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','content-full-access','(exact,service_actor)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','content-full-access','(exact,user)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','feature-beta-tester','(exact,organization)','{}','FEATURE_ROLE_ASSIGN','FEATURE_ROLE_ASSIGN',NULL,NULL,'actor_type','false','{admin,owner}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','FEATURE_ROLE_HOLDERS_READ'),
 ('platform','feature-beta-tester','(exact,user)','{}','FEATURE_ROLE_ASSIGN','FEATURE_ROLE_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','FEATURE_ROLE_HOLDERS_READ'),
 ('platform','feature-organization-creator','(exact,organization)','{}','FEATURE_ROLE_ASSIGN','FEATURE_ROLE_ASSIGN',NULL,NULL,'actor_type','false','{admin,owner}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','FEATURE_ROLE_HOLDERS_READ'),
 ('platform','feature-organization-creator','(exact,user)','{}','FEATURE_ROLE_ASSIGN','FEATURE_ROLE_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','FEATURE_ROLE_HOLDERS_READ'),
 ('platform','feature-vc-campaign','(exact,organization)','{}','FEATURE_ROLE_ASSIGN','FEATURE_ROLE_ASSIGN',NULL,NULL,'actor_type','false','{admin,owner}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','FEATURE_ROLE_HOLDERS_READ'),
 ('platform','feature-vc-campaign','(exact,user)','{}','FEATURE_ROLE_ASSIGN','FEATURE_ROLE_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','FEATURE_ROLE_HOLDERS_READ'),
 ('platform','feature-virtual-assistant','(exact,organization)','{}','FEATURE_ROLE_ASSIGN','FEATURE_ROLE_ASSIGN',NULL,NULL,'actor_type','false','{admin,owner}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','FEATURE_ROLE_HOLDERS_READ'),
 ('platform','feature-virtual-assistant','(exact,user)','{}','FEATURE_ROLE_ASSIGN','FEATURE_ROLE_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','FEATURE_ROLE_HOLDERS_READ'),
 ('platform','license-manager','(exact,service_actor)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','license-manager','(exact,user)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','operations-admin','(exact,service_actor)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','operations-admin','(exact,user)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','resource-admin','(exact,service_actor)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','resource-admin','(exact,user)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','roles-admin','(exact,service_actor)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN','1',NULL,'role','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','roles-admin','(exact,user)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN','1',NULL,'role','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','settings-admin','(exact,service_actor)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','settings-admin','(exact,user)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','spaces-reader','(exact,service_actor)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','spaces-reader','(exact,user)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','support','(exact,service_actor)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','support','(exact,user)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','users-admin','(exact,service_actor)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','users-admin','(exact,user)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('post','guest-contributor','(exact,guest)','{invite}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('post','guest-viewer','(exact,guest)','{invite}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('room','admin','(exact,service_actor)','{}','GRANT','GRANT',NULL,NULL,'role','false','{}','{messaging}','{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('room','admin','(exact,user)','{}','GRANT','GRANT',NULL,NULL,'role','false','{}','{messaging}','{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('room','admin','(exact,virtual_contributor)','{}','GRANT','GRANT',NULL,NULL,'role','false','{}','{messaging}','{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('room','member','(exact,service_actor)','{}','GRANT','GRANT',NULL,NULL,'role','false','{}','{messaging}','{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('room','member','(exact,user)','{}','GRANT','GRANT',NULL,NULL,'role','false','{}','{messaging}','{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('room','member','(exact,virtual_contributor)','{}','GRANT','GRANT',NULL,NULL,'role','false','{}','{messaging}','{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('space','admin','(exact,service_actor)','{}','GRANT','GRANT',NULL,NULL,'actor_type','true','{}',NULL,'{}','{}','member','false',NULL,'immediate','none','never',NULL),
 ('space','admin','(exact,user)','{invite}','GRANT','GRANT',NULL,NULL,'actor_type','true','{}',NULL,'{}','{}','member','false',NULL,'immediate','none','subspace_only',NULL),
 ('space','admin','(exact,virtual_contributor)','{}','GRANT','GRANT',NULL,NULL,'actor_type','true','{}',NULL,'{}','{}','member','false',NULL,'immediate','none','never',NULL),
 ('space','guest-contributor','(exact,guest)','{invite}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('space','guest-viewer','(exact,guest)','{invite}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('space','invitee','(exact,organization)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{admin,owner}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('space','invitee','(exact,user)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('space','invitee','(exact,virtual_contributor)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('space','inviter','(exact,service_actor)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('space','inviter','(exact,user)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('space','inviter','(exact,virtual_contributor)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('space','lead','(exact,organization)','{invite}','GRANT','GRANT','0','2','actor_type','true','{}','{platform}','{}','{}','member','false','ORGANIZATION_LEAD_ROLE_LIMIT_REACHED','immediate','organization_space_invitation','never',NULL),
 ('space','lead','(exact,organization)','{invite}','GRANT','GRANT','0','9','actor_type','true','{}','{space}','{}','{}','member','false','ORGANIZATION_LEAD_ROLE_LIMIT_REACHED','immediate','organization_space_invitation','never',NULL),
 ('space','lead','(exact,service_actor)','{}','GRANT','GRANT',NULL,NULL,'actor_type','true','{}',NULL,'{}','{}','member','false',NULL,'immediate','none','never',NULL),
 ('space','lead','(exact,user)','{invite}','GRANT','GRANT','0','2','actor_type','true','{}',NULL,'{}','{}','member','false',NULL,'immediate','none','subspace_only',NULL),
 ('space','lead','(exact,virtual_contributor)','{invite}','GRANT','GRANT','0','1','actor_type','true','{}',NULL,'{}','{}','member','false',NULL,'immediate','none','same_account_at_root',NULL),
 ('space','member','(any,)','{invite}','ASSIGN','GRANT',NULL,NULL,'actor_type','false',NULL,'{platform}','{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('space','member','(any,)','{invite}','ASSIGN','GRANT',NULL,NULL,'actor_type','false',NULL,'{space}','{}','{}',NULL,'true',NULL,'immediate','none','never',NULL),
 ('space','member','(exact,organization)','{invite}','ASSIGN','GRANT',NULL,NULL,'actor_type','false','{}','{platform}','{}','{}',NULL,'false',NULL,'immediate','organization_space_invitation','never',NULL),
 ('space','member','(exact,organization)','{invite}','ASSIGN','GRANT',NULL,NULL,'actor_type','false','{}','{space}','{}','{}',NULL,'true',NULL,'immediate','organization_space_invitation','never',NULL),
 ('space','member','(exact,service_actor)','{}','ASSIGN','GRANT',NULL,NULL,'actor_type','false','{}','{platform}','{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('space','member','(exact,service_actor)','{}','ASSIGN','GRANT',NULL,NULL,'actor_type','false','{}','{space}','{}','{}',NULL,'true',NULL,'immediate','none','never',NULL),
 ('space','member','(exact,user)','{join,apply,invite}','ASSIGN','GRANT',NULL,NULL,'actor_type','false','{}','{platform}','{}','{}',NULL,'false',NULL,'immediate','none','subspace_only',NULL),
 ('space','member','(exact,user)','{join,apply,invite}','ASSIGN','GRANT',NULL,NULL,'actor_type','false','{}','{space}','{}','{}',NULL,'true',NULL,'immediate','none','subspace_only',NULL),
 ('space','member','(exact,virtual_contributor)','{invite}','ASSIGN','GRANT',NULL,NULL,'actor_type','false','{}','{platform}','{}','{}',NULL,'false',NULL,'immediate','none','same_account_at_root',NULL),
 ('space','member','(exact,virtual_contributor)','{invite}','ASSIGN','GRANT',NULL,NULL,'actor_type','false','{}','{space}','{}','{}',NULL,'true',NULL,'immediate','none','same_account_at_root',NULL),
 ('user','owner','(exact,user)','{}','GRANT','GRANT','1','1','actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('account','admin','(any,)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('account','owner','(any,)','{}','GRANT','GRANT','1','1','role','false','{}',NULL,'{}','{}',NULL,'false',NULL,'deferred_parent','none','never',NULL),
 ('document','guest-contributor','(any,)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{document_draft}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('document','guest-viewer','(any,)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{document_draft}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('organization','admin','(any,)','{}','PLATFORM_SUPPORT_ORG_MEMBERSHIP','PLATFORM_SUPPORT_ORG_MEMBERSHIP',NULL,'0','actor_type','false','{}',NULL,'{}','{}','associate','false','EXTRA_ROLE_LIMIT_REACHED','immediate','none','never',NULL),
 ('organization','associate','(any,)','{}','ASSIGN','PLATFORM_SUPPORT_ORG_MEMBERSHIP',NULL,'0','actor_type','false','{}',NULL,'{}','{}',NULL,'false','EXTRA_ROLE_LIMIT_REACHED','immediate','none','never',NULL),
 ('organization','owner','(any,)','{}','PLATFORM_SUPPORT_ORG_MEMBERSHIP','PLATFORM_SUPPORT_ORG_MEMBERSHIP',NULL,'0','actor_type','false','{}',NULL,'{}','{}','associate','false','EXTRA_ROLE_LIMIT_REACHED','immediate','none','never',NULL),
 ('platform','audit-reader','(any,)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','content-full-access','(any,)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','feature-beta-tester','(any,)','{}','FEATURE_ROLE_ASSIGN','FEATURE_ROLE_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','FEATURE_ROLE_HOLDERS_READ'),
 ('platform','feature-organization-creator','(any,)','{}','FEATURE_ROLE_ASSIGN','FEATURE_ROLE_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','FEATURE_ROLE_HOLDERS_READ'),
 ('platform','feature-vc-campaign','(any,)','{}','FEATURE_ROLE_ASSIGN','FEATURE_ROLE_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','FEATURE_ROLE_HOLDERS_READ'),
 ('platform','feature-virtual-assistant','(any,)','{}','FEATURE_ROLE_ASSIGN','FEATURE_ROLE_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','FEATURE_ROLE_HOLDERS_READ'),
 ('platform','license-manager','(any,)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','operations-admin','(any,)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','resource-admin','(any,)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','roles-admin','(any,)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN','1',NULL,'role','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','settings-admin','(any,)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','spaces-reader','(any,)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','support','(any,)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('platform','users-admin','(any,)','{}','PLATFORM_ROLES_ASSIGN','PLATFORM_ROLES_ASSIGN',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never','PLATFORM_ROLE_HOLDERS_READ'),
 ('post','guest-contributor','(any,)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('post','guest-viewer','(any,)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('room','admin','(any,)','{}','GRANT','GRANT',NULL,NULL,'role','false','{}','{messaging}','{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('room','member','(any,)','{}','GRANT','GRANT',NULL,NULL,'role','false','{}','{messaging}','{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('space','admin','(any,)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}','member','false',NULL,'immediate','none','subspace_only',NULL),
 ('space','guest-contributor','(any,)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('space','guest-viewer','(any,)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('space','invitee','(any,)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('space','inviter','(any,)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL),
 ('space','lead','(any,)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}','member','false',NULL,'immediate','none','subspace_only',NULL),
 ('user','owner','(any,)','{}','GRANT','GRANT',NULL,NULL,'actor_type','false','{}',NULL,'{}','{}',NULL,'false',NULL,'immediate','none','never',NULL);

-- entity_type_allowed_hierarchy: types/entity_type_allowed_hierarchy.tsv (68 rows)
INSERT INTO public.entity_type_allowed_hierarchy (parent_type,child_type,max_depth) VALUES
 ('platform','space',NULL),
 ('platform','template',NULL),
 ('platform','user',NULL),
 ('platform','organization',NULL),
 ('platform','guest',NULL),
 ('platform','parked_actor',NULL),
 ('user','account',NULL),
 ('organization','account',NULL),
 ('account','virtual_contributor',NULL),
 ('template','space',NULL),
 ('template','post',NULL),
 ('template','document',NULL),
 ('space','post',NULL),
 ('space','room',NULL),
 ('space','template',NULL),
 ('space','document',NULL),
 ('account','document',NULL),
 ('post','post','1'),
 ('post','document',NULL),
 ('post','room',NULL),
 ('space','space','2'),
 ('platform','service_actor',NULL),
 ('user','document',NULL),
 ('organization','document',NULL),
 ('virtual_contributor','document',NULL),
 ('document','room',NULL),
 ('virtual_contributor','knowledge_base',NULL),
 ('knowledge_base','post',NULL),
 ('account','innovation_pack',NULL),
 ('account','innovation_hub',NULL),
 ('platform','anonymous',NULL),
 ('innovation_pack','template',NULL),
 ('platform','forum',NULL),
 ('forum','forum_category',NULL),
 ('forum_category','post',NULL),
 ('platform','messaging',NULL),
 ('messaging','room',NULL),
 ('room','document',NULL),
 ('platform','ai_server',NULL),
 ('ai_server','ai_persona',NULL),
 ('platform','licensing',NULL),
 ('platform','tombstones',NULL),
 ('tombstones','space',NULL),
 ('innovation_pack','document',NULL),
 ('platform','document',NULL),
 ('knowledge_base','document',NULL),
 ('platform','membership_request',NULL),
 ('space','membership_request',NULL),
 ('organization','membership_request',NULL),
 ('document','membership_request',NULL),
 ('platform','tombstone',NULL),
 ('template','tombstone',NULL),
 ('space','tombstone',NULL),
 ('account','tombstone',NULL),
 ('post','tombstone',NULL),
 ('user','tombstone',NULL),
 ('organization','tombstone',NULL),
 ('virtual_contributor','tombstone',NULL),
 ('document','tombstone',NULL),
 ('knowledge_base','tombstone',NULL),
 ('innovation_pack','tombstone',NULL),
 ('forum_category','tombstone',NULL),
 ('messaging','tombstone',NULL),
 ('room','tombstone',NULL),
 ('user','parked_actor',NULL),
 ('organization','parked_actor',NULL),
 ('account','parked_actor',NULL),
 ('parked_actor','tombstone',NULL);

-- entity_list_order: types/entity_list_order.tsv (1 rows)
INSERT INTO public.entity_list_order (kind,column_name,descending) VALUES
 ('innovation_pack','created_at','true');

-- delete_blocker_kind: types/delete_blocker_kind.tsv (4 rows)
INSERT INTO public.delete_blocker_kind (kind,meaning,resource_kinds) VALUES
 ('CHILD_SPACES','Contains child spaces','{space}'),
 ('HOSTED','Hosts resources that must be transferred or deleted first','{space,virtual_contributor,innovation_pack,innovation_hub}'),
 ('LAST_HOLDER','Is the last holder required by the resource role policy','{organization}'),
 ('KNOWLEDGE_USERS','Uses this space as a knowledge source','{virtual_contributor}');

-- fact_type: attributes/fact_type.tsv (26 rows)
INSERT INTO public.fact_type (fact_id,entity_type,default_value,machine,value_kind) VALUES
 ('allow_callouts','space',DEFAULT,DEFAULT,'boolean'),
 ('allow_guests','space','(boolean,f,,)',DEFAULT,'boolean'),
 ('allow_platform_support_as_admin','space','(boolean,f,,)',DEFAULT,'boolean'),
 ('allow_subspaces','space',DEFAULT,DEFAULT,'boolean'),
 ('inherit_membership','space',DEFAULT,DEFAULT,'boolean'),
 ('membership_policy','space',DEFAULT,DEFAULT,'string'),
 ('parent_rights_policy','space',DEFAULT,DEFAULT,'string'),
 ('subspace_invites','space','(boolean,f,,)',DEFAULT,'boolean'),
 ('visibility','space',DEFAULT,'space','string'),
 ('allow_callouts','knowledge_base','(boolean,f,,)',DEFAULT,'boolean'),
 ('contents_visible','knowledge_base','(boolean,f,,)',DEFAULT,'boolean'),
 ('comments_enabled','post','(boolean,t,,)',DEFAULT,'boolean'),
 ('discussion_privacy','post','(string,,,authenticated)',DEFAULT,'string'),
 ('draft_filter','post','(string,,,published)','post','string'),
 ('content_update','document','(string,,,contributors)',DEFAULT,'string'),
 ('lifecycle_state','membership_request',DEFAULT,DEFAULT,'string'),
 ('who_may_read','virtual_contributor','(string,,,host_community)',DEFAULT,'string'),
 ('response_readers','post',DEFAULT,DEFAULT,'string'),
 ('promote','space','(boolean,f,,)',DEFAULT,'boolean'),
 ('promote','innovation_pack','(boolean,f,,)',DEFAULT,'boolean'),
 ('promote','virtual_contributor','(boolean,f,,)',DEFAULT,'boolean'),
 ('contact','user','(string,,,any_registered)',DEFAULT,'string'),
 ('contact','organization','(string,,,any_registered)',DEFAULT,'string'),
 ('contact','virtual_contributor','(string,,,any_registered)',DEFAULT,'string'),
 ('email_contact','user','(boolean,f,,)',DEFAULT,'boolean'),
 ('archived','forum_category','(boolean,f,,)',DEFAULT,'boolean');

-- post_kind: types/post_kind.tsv (13 rows)
INSERT INTO public.post_kind (kind,role,content_table,templatable,has_room,live_collab,computed,options) VALUES
 ('contributors','content',NULL,'true','true','false','true','{"cross_space_transfer":true,"max_per_contributor_default":null}'),
 ('cta','content','link','true','true','false','false','{"content":{"role":"cta"},"edit_schema":{"type":"object","properties":{"uri":{"type":"string"},"title":{"type":["string","null"]}},"additionalProperties":false},"cross_space_transfer":true,"max_per_contributor_default":null}'),
 ('document','both','document','true','true','true','false','{"cross_space_transfer":true,"max_per_contributor_default":null}'),
 ('event','content',NULL,'true','true','false','false','{"cross_space_transfer":true,"max_per_contributor_default":null}'),
 ('form','content',NULL,'true','true','false','false','{"cross_space_transfer":false,"max_per_contributor_default":1}'),
 ('form_response','response',NULL,'false','false','false','false','{"form":{"answer_max_utf16":{"long_text":2048,"short_text":512}},"cross_space_transfer":false,"max_per_contributor_default":null}'),
 ('gallery','content','gallery_item','true','true','false','false','{"cross_space_transfer":true,"max_per_contributor_default":null}'),
 ('link','response','link','true','true','false','false','{"content":{"role":"item"},"edit_schema":{"type":"object","properties":{"uri":{"type":"string"},"title":{"type":["string","null"]}},"additionalProperties":false},"cross_space_transfer":false,"max_per_contributor_default":null}'),
 ('poll','content','label','true','true','false','false','{"content":{"choice_set":"core.poll_option"},"edit_schema":{"type":"object","properties":{"question":{"type":"string"}},"additionalProperties":false},"cross_space_transfer":true,"max_per_contributor_default":null}'),
 ('spaces','content',NULL,'true','true','false','true','{"cross_space_transfer":true,"max_per_contributor_default":null}'),
 ('task','response',NULL,'true','true','false','false','{"cross_space_transfer":false,"max_per_contributor_default":null}'),
 ('task_board','content',NULL,'true','true','false','false','{"cross_space_transfer":true,"max_per_contributor_default":null}'),
 ('text','both',NULL,'true','true','false','false','{"cross_space_transfer":true,"max_per_contributor_default":null}');

-- template_kind: types/template_kind.tsv (6 rows)
INSERT INTO public.template_kind (kind,body_root_type,section_name,choice_set_name,picker_filter) VALUES
 ('classification',NULL,NULL,'core.classification','{}'),
 ('document','document',NULL,NULL,'{}'),
 ('guidelines',NULL,'core.guidelines',NULL,'{}'),
 ('post','post',NULL,NULL,'{}'),
 ('response_default',NULL,'core.response_default',NULL,'{}'),
 ('space','space',NULL,NULL,'{}');

-- template_slot: types/template_slot.tsv (5 rows)
INSERT INTO public.template_slot (slot,owner_type,kind,owner_root,level,inherit_slot) VALUES
 ('space_l0','platform','space','false','0',NULL),
 ('subspace','platform','space','false',NULL,NULL),
 ('subspace_default','space','space','true',NULL,'subspace'),
 ('tutorials','platform','space','false',NULL,NULL),
 ('vc_knowledge','platform','space','false',NULL,NULL);

-- lifecycle_state: attributes/lifecycle_state.tsv (55 rows)
INSERT INTO public.lifecycle_state (kind,state,initial,principal,effect) VALUES
 ('agent','disabled','f','f',DEFAULT),
 ('agent','failed','f','t',DEFAULT),
 ('agent','initializing','t','t',DEFAULT),
 ('agent','ready','t','t',DEFAULT),
 ('ai_invocation','awaiting_confirmation','f','t',DEFAULT),
 ('ai_invocation','done','f','t',DEFAULT),
 ('ai_invocation','failed','f','t',DEFAULT),
 ('ai_invocation','pending','t','t',DEFAULT),
 ('ai_invocation','running','f','t',DEFAULT),
 ('attestation','cancelled','f','t',DEFAULT),
 ('attestation','expired','f','t',DEFAULT),
 ('attestation','failed','f','t',DEFAULT),
 ('attestation','invalid','f','t',DEFAULT),
 ('attestation','pending','t','t',DEFAULT),
 ('attestation','valid','t','t',DEFAULT),
 ('identity_binding','bound','t','f',DEFAULT),
 ('identity_binding','deleted','f','f',DEFAULT),
 ('identity_binding','unconfirmed','f','f',DEFAULT),
 ('membership_request:application','approved','f','t',DEFAULT),
 ('membership_request:application','approving','f','t',DEFAULT),
 ('membership_request:application','archived','f','t',DEFAULT),
 ('membership_request:application','cancelled','f','t',DEFAULT),
 ('membership_request:application','new','t','t',DEFAULT),
 ('membership_request:application','rejected','f','t',DEFAULT),
 ('membership_request:invitation','accepted','f','t',DEFAULT),
 ('membership_request:invitation','accepting','f','t',DEFAULT),
 ('membership_request:invitation','archived','f','t',DEFAULT),
 ('membership_request:invitation','cancelled','f','t',DEFAULT),
 ('membership_request:invitation','invited','t','t',DEFAULT),
 ('membership_request:invitation','rejected','f','t',DEFAULT),
 ('membership_request:offer','cancelled','f','t',DEFAULT),
 ('membership_request:offer','open','t','t',DEFAULT),
 ('membership_request:platform_invitation','archived','f','t',DEFAULT),
 ('membership_request:platform_invitation','cancelled','f','t',DEFAULT),
 ('membership_request:platform_invitation','invited','t','t',DEFAULT),
 ('notification_delivery','dead_letter','f','f',DEFAULT),
 ('notification_delivery','sending','t','f',DEFAULT),
 ('notification_delivery','sent','f','f',DEFAULT),
 ('notification_delivery','sent_unknown','f','f',DEFAULT),
 ('notification_delivery','suppressed','t','f',DEFAULT),
 ('organization:status','active','t','t',DEFAULT),
 ('organization:verification','archived','f','t',DEFAULT),
 ('organization:verification','manually_verified','f','t',DEFAULT),
 ('organization:verification','not_verified','t','t',DEFAULT),
 ('organization:verification','rejected','f','t',DEFAULT),
 ('organization:verification','verification_pending','f','t',DEFAULT),
 ('parked_actor','parked','t','f',DEFAULT),
 ('post','archived','f','t',DEFAULT),
 ('post','draft','t','t',DEFAULT),
 ('post','published','t','t',DEFAULT),
 ('space','active','t','t',DEFAULT),
 ('space','archived','f','t',DEFAULT),
 ('space','demo','t','t',DEFAULT),
 ('space','inactive','f','t',DEFAULT),
 ('user','active','t','t',DEFAULT);

-- lifecycle_transition: attributes/lifecycle_transition.tsv (78 rows)
INSERT INTO public.lifecycle_transition (kind,from_state,event,to_state,privilege,control) VALUES
 ('agent','disabled','enable','ready','UPDATE','privilege'),
 ('agent','disabled','reingest','initializing','UPDATE','privilege'),
 ('agent','failed','disable','disabled','UPDATE','privilege'),
 ('agent','failed','reingest','initializing','UPDATE','privilege'),
 ('agent','initializing','fail','failed',DEFAULT,'read'),
 ('agent','initializing','ready','ready',DEFAULT,'read'),
 ('agent','ready','disable','disabled','UPDATE','privilege'),
 ('agent','ready','reingest','initializing','UPDATE','privilege'),
 ('ai_invocation','awaiting_confirmation','confirm','running',DEFAULT,'self'),
 ('ai_invocation','awaiting_confirmation','decline','done',DEFAULT,'self'),
 ('ai_invocation','awaiting_confirmation','expire','failed',DEFAULT,'read'),
 ('ai_invocation','pending','fail','failed',DEFAULT,'read'),
 ('ai_invocation','pending','start','running',DEFAULT,'read'),
 ('ai_invocation','running','fail','failed',DEFAULT,'read'),
 ('ai_invocation','running','finish','done',DEFAULT,'read'),
 ('ai_invocation','running','propose','awaiting_confirmation',DEFAULT,'read'),
 ('attestation','pending','cancel','cancelled',DEFAULT,'read'),
 ('attestation','pending','expire','expired',DEFAULT,'read'),
 ('attestation','pending','fail','failed',DEFAULT,'read'),
 ('attestation','pending','reject','invalid',DEFAULT,'read'),
 ('attestation','pending','verify','valid',DEFAULT,'read'),
 ('attestation','valid','expire','expired',DEFAULT,'read'),
 ('identity_binding','bound','delete','deleted',DEFAULT,'read'),
 ('identity_binding','bound','unconfirm','unconfirmed',DEFAULT,'read'),
 ('identity_binding','unconfirmed','confirm','bound',DEFAULT,'read'),
 ('identity_binding','unconfirmed','delete','deleted',DEFAULT,'read'),
 ('membership_request:application','approving','APPROVED','approved','GRANT','privilege'),
 ('membership_request:application','approving','REJECT','rejected','UPDATE','privilege'),
 ('membership_request:application','new','APPROVE','approving','GRANT','privilege'),
 ('membership_request:application','new','CANCEL','cancelled','DELETE','privilege'),
 ('membership_request:application','new','REJECT','rejected','UPDATE','privilege'),
 ('membership_request:application','rejected','ARCHIVE','archived','UPDATE','privilege'),
 ('membership_request:application','rejected','REOPEN','new','UPDATE','privilege'),
 ('membership_request:invitation','accepting','ACCEPTED','accepted','ROLESET_ENTRY_ROLE_INVITE_ACCEPT','privilege'),
 ('membership_request:invitation','accepting','CANCEL','cancelled','DELETE','privilege'),
 ('membership_request:invitation','invited','ACCEPT','accepting','ROLESET_ENTRY_ROLE_INVITE_ACCEPT','privilege'),
 ('membership_request:invitation','invited','CANCEL','cancelled','DELETE','privilege'),
 ('membership_request:invitation','invited','REJECT','rejected','ROLESET_ENTRY_ROLE_INVITE_ACCEPT','privilege'),
 ('membership_request:invitation','rejected','ARCHIVE','archived','UPDATE','privilege'),
 ('membership_request:offer','open','CANCEL','cancelled','DELETE','privilege'),
 ('membership_request:platform_invitation','invited','CANCEL','cancelled','DELETE','privilege'),
 ('membership_request:platform_invitation','invited','CLAIM','archived',DEFAULT,'system'),
 ('notification_delivery','dead_letter','erase','suppressed',DEFAULT,'read'),
 ('notification_delivery','sending','exhaust','dead_letter',DEFAULT,'read'),
 ('notification_delivery','sending','expire','dead_letter',DEFAULT,'read'),
 ('notification_delivery','sending','sent','sent',DEFAULT,'read'),
 ('notification_delivery','sending','suppress','suppressed',DEFAULT,'read'),
 ('notification_delivery','sending','unknown','sent_unknown',DEFAULT,'read'),
 ('notification_delivery','sent','erase','suppressed',DEFAULT,'read'),
 ('notification_delivery','sent_unknown','exhaust','dead_letter',DEFAULT,'read'),
 ('notification_delivery','sent_unknown','expire','dead_letter',DEFAULT,'read'),
 ('notification_delivery','sent_unknown','retry','sending',DEFAULT,'read'),
 ('notification_delivery','sent_unknown','suppress','suppressed',DEFAULT,'read'),
 ('organization:verification','manually_verified','reset','not_verified','VERIFY_ORGANIZATION','privilege'),
 ('organization:verification','not_verified','verification_request','verification_pending','REQUEST_ORGANIZATION_VERIFICATION','privilege'),
 ('organization:verification','rejected','archive','archived','VERIFY_ORGANIZATION','privilege'),
 ('organization:verification','rejected','reopen','not_verified','VERIFY_ORGANIZATION','privilege'),
 ('organization:verification','verification_pending','manually_verify','manually_verified','VERIFY_ORGANIZATION','privilege'),
 ('organization:verification','verification_pending','reject','rejected','REQUEST_ORGANIZATION_VERIFICATION','privilege'),
 ('post','archived','archive','archived','UPDATE','privilege'),
 ('post','archived','restore','published','UPDATE','privilege'),
 ('post','draft','publish','published','UPDATE','privilege'),
 ('post','draft','unpublish','draft','UPDATE','privilege'),
 ('post','published','archive','archived','UPDATE','privilege'),
 ('post','published','publish','published','UPDATE','privilege'),
 ('post','published','unpublish','draft','UPDATE','privilege'),
 ('space','active','archive','archived','ACCOUNT_LICENSE_MANAGE','privilege'),
 ('space','active','deactivate','inactive','ACCOUNT_LICENSE_MANAGE','privilege'),
 ('space','active','demo','demo','ACCOUNT_LICENSE_MANAGE','privilege'),
 ('space','archived','deactivate','inactive','ACCOUNT_LICENSE_MANAGE','privilege'),
 ('space','archived','demo','demo','ACCOUNT_LICENSE_MANAGE','privilege'),
 ('space','archived','restore','active','ACCOUNT_LICENSE_MANAGE','privilege'),
 ('space','demo','activate','active','ACCOUNT_LICENSE_MANAGE','privilege'),
 ('space','demo','archive','archived','ACCOUNT_LICENSE_MANAGE','privilege'),
 ('space','demo','deactivate','inactive','ACCOUNT_LICENSE_MANAGE','privilege'),
 ('space','inactive','activate','active','ACCOUNT_LICENSE_MANAGE','privilege'),
 ('space','inactive','archive','archived','ACCOUNT_LICENSE_MANAGE','privilege'),
 ('space','inactive','demo','demo','ACCOUNT_LICENSE_MANAGE','privilege');

-- ai_engine: platform/ai_engine.tsv (6 rows)
INSERT INTO public.ai_engine (name,subject,capabilities,enabled) VALUES
 ('expert','ai.invoke.expert','{"ingest": true, "history": true, "model_card": {"isExternal": false, "hostingLocation": "Sweden, EU", "isUsingOpenWeightsModel": false, "canAccessWebWhenAnswering": false, "additionalTechnicalDetails": "https://huggingface.co/mistralai/Mistral-Small-Instruct-2409/tree/main", "isInteractionDataUsedForTraining": false, "areAnswersRestrictedToBodyOfKnowledge": "Yes"}, "display_name": "Alkemio AI", "prompt_graph": true}','true'),
 ('generic','ai.invoke.generic','{"ingest": true, "history": true, "model_card": {"isExternal": true, "hostingLocation": "Unknown", "isUsingOpenWeightsModel": true, "canAccessWebWhenAnswering": true, "additionalTechnicalDetails": "https://platform.openai.com/docs/overview", "isInteractionDataUsedForTraining": null, "areAnswersRestrictedToBodyOfKnowledge": "No"}, "display_name": "External AI", "prompt_graph": true, "external_config": true}','true'),
 ('guidance','ai.invoke.guidance','{"ingest": true, "history": true, "model_card": {"isExternal": false, "hostingLocation": "Sweden, EU", "isUsingOpenWeightsModel": false, "canAccessWebWhenAnswering": false, "additionalTechnicalDetails": "https://huggingface.co/mistralai/Mistral-Small-Instruct-2409/tree/main", "isInteractionDataUsedForTraining": false, "areAnswersRestrictedToBodyOfKnowledge": "Yes"}, "display_name": "Alkemio AI"}','true'),
 ('openai-assistant','ai.invoke.openai_assistant','{"model_card": {"isExternal": false, "hostingLocation": "Unknown", "isUsingOpenWeightsModel": true, "canAccessWebWhenAnswering": false, "additionalTechnicalDetails": "https://platform.openai.com/docs/assistants/overview", "isInteractionDataUsedForTraining": null, "areAnswersRestrictedToBodyOfKnowledge": "Yes, when provided"}, "display_name": "External AI Assistant", "external_config": true}','true'),
 ('libra-flow','ai.invoke.libra-flow','{"model_card": {"isExternal": true, "hostingLocation": "Unknown", "isUsingOpenWeightsModel": true, "canAccessWebWhenAnswering": true, "additionalTechnicalDetails": "https://platform.openai.com/docs/overview", "isInteractionDataUsedForTraining": null, "areAnswersRestrictedToBodyOfKnowledge": "Yes"}, "display_name": "External AI", "external_config": true}','true'),
 ('community-manager',NULL,'{"model_card": {"isExternal": false, "hostingLocation": "Sweden, EU", "isUsingOpenWeightsModel": false, "canAccessWebWhenAnswering": false, "additionalTechnicalDetails": "https://huggingface.co/mistralai/Mistral-Small-Instruct-2409/tree/main", "isInteractionDataUsedForTraining": false, "areAnswersRestrictedToBodyOfKnowledge": "Yes"}, "display_name": "Alkemio AI"}','false');

-- agent_config_secret_path: platform/agent_config_secret_path.tsv (1 rows)
INSERT INTO public.agent_config_secret_path (kind,input_path,reference_path) VALUES
 ('vc','/external/api_key','/external/secret_id');

-- platform_actor_seed: platform/platform_actor_seed.tsv (7 rows)
INSERT INTO public.platform_actor_seed (handle,entity_type,source_type) VALUES
 ('legacy-unrecorded-creator','parked_actor','user'),
 ('legacy-unrecorded-updater','parked_actor','user'),
 ('legacy-unrecorded-verifier','parked_actor','user'),
 ('legacy-unrecorded-revoker','parked_actor','user'),
 ('legacy-unrecorded-issuer','parked_actor','user'),
 ('legacy-unrecorded-assigner','parked_actor','user'),
 ('legacy-unrecorded-decider','parked_actor','user');

-- retention_policy: platform/retention_policy.tsv (3 rows)
INSERT INTO public.retention_policy (family,relation,clock_column,action) VALUES
 ('attestation','attestation','session','expire'),
 ('credential','credential','expires_at','delete'),
 ('offer','membership_request','expires_at','delete');

-- reserved_handle: platform/reserved_handle.tsv (169 rows)
INSERT INTO public.reserved_handle (scope,handle,exempt_entity_types) VALUES
 ('root','404','{}'),
 ('root','500','{}'),
 ('root','about','{}'),
 ('root','access-token','{}'),
 ('root','admin','{}'),
 ('root','admin-help','{}'),
 ('root','alchemy','{}'),
 ('root','alkemio','{}'),
 ('root','alkemio-bv','{}'),
 ('root','alkemiobv','{}'),
 ('root','alkemio-foundation','{}'),
 ('root','alkemiofoundation','{}'),
 ('root','announcements','{}'),
 ('root','api','{}'),
 ('root','auth','{}'),
 ('root','authentication','{}'),
 ('root','authorization','{}'),
 ('root','bitcoin','{}'),
 ('root','c','{}'),
 ('root','calendar','{}'),
 ('root','callback','{}'),
 ('root','cherrytwist','{}'),
 ('root','community','{}'),
 ('root','confirm','{}'),
 ('root','confirmation','{}'),
 ('root','contact','{}'),
 ('root','contact-us','{}'),
 ('root','contributors','{}'),
 ('root','cookie','{}'),
 ('root','cookie-policy','{}'),
 ('root','create','{}'),
 ('root','create-account','{}'),
 ('root','create-space','{}'),
 ('root','create-subspace','{}'),
 ('root','create-user','{}'),
 ('root','create-vc','{}'),
 ('root','crypto','{}'),
 ('root','dashboard','{}'),
 ('root','docs','{}'),
 ('root','documentation','{}'),
 ('root','error','{}'),
 ('root','eula','{}'),
 ('root','event','{}'),
 ('root','events','{}'),
 ('root','fake','{}'),
 ('root','faq','{}'),
 ('root','features','{}'),
 ('root','feedback','{}'),
 ('root','flows','{}'),
 ('root','forum','{}'),
 ('root','free','{}'),
 ('root','gdpr','{}'),
 ('root','giveaway','{}'),
 ('root','graphql','{}'),
 ('root','graphql-api','{}'),
 ('root','guides','{}'),
 ('root','hacker','{}'),
 ('root','help','{}'),
 ('root','home','{}'),
 ('root','hub','{}'),
 ('root','identity','{}'),
 ('root','identity-verification','{}'),
 ('root','initiative','{}'),
 ('root','innovation-hub','{}'),
 ('root','innovation-hubs','{}'),
 ('root','innovation-library','{}'),
 ('root','innovation-pack','{}'),
 ('root','innovation-packs','{}'),
 ('root','landing','{}'),
 ('root','legal','{}'),
 ('root','legal-notice','{}'),
 ('root','legal-terms','{}'),
 ('root','login','{}'),
 ('root','logout','{}'),
 ('root','malware','{}'),
 ('root','messages','{}'),
 ('root','moderator','{}'),
 ('root','money','{}'),
 ('root','nda','{}'),
 ('root','news','{}'),
 ('root','notifications','{}'),
 ('root','null','{}'),
 ('root','oauth','{}'),
 ('root','office','{}'),
 ('root','official','{}'),
 ('root','official-features','{}'),
 ('root','official-support','{}'),
 ('root','org','{}'),
 ('root','organization','{}'),
 ('root','p','{}'),
 ('root','partners','{}'),
 ('root','phishing','{}'),
 ('root','privacy','{}'),
 ('root','privacy-notice','{}'),
 ('root','privacy-policy','{}'),
 ('root','profile','{}'),
 ('root','project','{}'),
 ('root','public','{}'),
 ('root','recovery','{}'),
 ('root','register','{}'),
 ('root','registration','{}'),
 ('root','releases','{}'),
 ('root','report','{}'),
 ('root','required','{}'),
 ('root','resources','{}'),
 ('root','rest','{}'),
 ('root','restricted','{}'),
 ('root','root','{}'),
 ('root','root-admin','{}'),
 ('root','root-user','{}'),
 ('root','scam','{}'),
 ('root','search','{}'),
 ('root','security','{}'),
 ('root','settings','{}'),
 ('root','sign_up','{}'),
 ('root','socket','{}'),
 ('root','space','{}'),
 ('root','spaces','{}'),
 ('root','start','{}'),
 ('root','subspace','{}'),
 ('root','support','{}'),
 ('root','support-team','{}'),
 ('root','system','{}'),
 ('root','team','{}'),
 ('root','terms','{}'),
 ('root','terms-and-conditions','{}'),
 ('root','terms-of-service','{}'),
 ('root','test','{}'),
 ('root','timeline','{}'),
 ('root','token','{}'),
 ('root','undefined','{}'),
 ('root','updates','{}'),
 ('root','user','{}'),
 ('root','validate','{}'),
 ('root','validation','{}'),
 ('root','vc','{}'),
 ('root','verify','{}'),
 ('root','verify-account','{}'),
 ('root','verify-email','{}'),
 ('root','verify-identity','{}'),
 ('root','verify-phone','{}'),
 ('root','virtual-contributor','{}'),
 ('root','virtualcontributor','{}'),
 ('root','virtual-contributors','{}'),
 ('root','websocket','{}'),
 ('root','welcome','{}'),
 ('root','workspace','{}'),
 ('root','ws','{}'),
 ('all','about','{post}'),
 ('all','calendar','{post}'),
 ('all','challenges','{post}'),
 ('all','collaboration','{post}'),
 ('all','community','{post}'),
 ('all','contribute','{post}'),
 ('all','custom','{post}'),
 ('all','dashboard','{post}'),
 ('all','discussion','{post}'),
 ('all','explore','{post}'),
 ('all','knowledge-base','{post}'),
 ('all','new','{post}'),
 ('all','opportunities','{post}'),
 ('all','releases','{forum_category,post}'),
 ('all','settings','{post}'),
 ('all','subspaces','{post}'),
 ('space','memos','{}'),
 ('space','whiteboards','{}'),
 ('post','memos','{}'),
 ('post','posts','{}'),
 ('post','whiteboards','{}');

-- license_plan: platform/license_plan.tsv (1 rows)
INSERT INTO public.license_plan (name,scope,tier,auto_assign_to,pricing) VALUES
 ('Base account','account','free','{user,organization}','{"is_free":true}');

-- entity: platform/entity.tsv (16 rows)
INSERT INTO public.entity (id,entity_type,parent_id,handle,created_by) VALUES
 ('00000000-0000-0000-0000-000000000001','platform','00000000-0000-0000-0000-000000000001',NULL,'00000000-0000-0000-0000-00000000000b'),
 ('00000000-0000-0000-0000-000000000002','messaging','00000000-0000-0000-0000-000000000001',NULL,'00000000-0000-0000-0000-00000000000b'),
 ('00000000-0000-0000-0000-000000000003','ai_server','00000000-0000-0000-0000-000000000001',NULL,'00000000-0000-0000-0000-00000000000b'),
 ('00000000-0000-0000-0000-000000000004','licensing','00000000-0000-0000-0000-000000000001',NULL,'00000000-0000-0000-0000-00000000000b'),
 ('00000000-0000-0000-0000-000000000005','forum','00000000-0000-0000-0000-000000000001',NULL,'00000000-0000-0000-0000-00000000000b'),
 ('00000000-0000-0000-0000-000000000006','tombstones','00000000-0000-0000-0000-000000000001',NULL,'00000000-0000-0000-0000-00000000000b'),
 ('00000000-0000-0000-0000-000000000030','forum_category','00000000-0000-0000-0000-000000000005','releases','00000000-0000-0000-0000-00000000000b'),
 ('00000000-0000-0000-0000-000000000031','forum_category','00000000-0000-0000-0000-000000000005','newsletter','00000000-0000-0000-0000-00000000000b'),
 ('00000000-0000-0000-0000-000000000032','forum_category','00000000-0000-0000-0000-000000000005','tips-and-tricks','00000000-0000-0000-0000-00000000000b'),
 ('00000000-0000-0000-0000-000000000033','forum_category','00000000-0000-0000-0000-000000000005','help','00000000-0000-0000-0000-00000000000b'),
 ('00000000-0000-0000-0000-000000000034','forum_category','00000000-0000-0000-0000-000000000005','platform-functionalities','00000000-0000-0000-0000-00000000000b'),
 ('00000000-0000-0000-0000-000000000035','forum_category','00000000-0000-0000-0000-000000000005','community-building','00000000-0000-0000-0000-00000000000b'),
 ('00000000-0000-0000-0000-000000000036','forum_category','00000000-0000-0000-0000-000000000005','challenge-centric','00000000-0000-0000-0000-00000000000b'),
 ('00000000-0000-0000-0000-000000000037','forum_category','00000000-0000-0000-0000-000000000005','other','00000000-0000-0000-0000-00000000000b'),
 ('00000000-0000-0000-0000-000000000008','anonymous','00000000-0000-0000-0000-000000000001',NULL,'00000000-0000-0000-0000-00000000000b'),
 ('00000000-0000-0000-0000-00000000000b','service_actor','00000000-0000-0000-0000-000000000001','core','00000000-0000-0000-0000-00000000000b');

-- profile: platform/profile.tsv (12 rows)
INSERT INTO public.profile (entity_id,entity_type,display_name) VALUES
 ('00000000-0000-0000-0000-000000000001','platform','Alkemio'),
 ('00000000-0000-0000-0000-000000000005','forum','Forum'),
 ('00000000-0000-0000-0000-000000000030','forum_category','releases'),
 ('00000000-0000-0000-0000-000000000031','forum_category','newsletter'),
 ('00000000-0000-0000-0000-000000000032','forum_category','tips-and-tricks'),
 ('00000000-0000-0000-0000-000000000033','forum_category','help'),
 ('00000000-0000-0000-0000-000000000034','forum_category','platform-functionalities'),
 ('00000000-0000-0000-0000-000000000035','forum_category','community-building'),
 ('00000000-0000-0000-0000-000000000036','forum_category','challenge-centric'),
 ('00000000-0000-0000-0000-000000000037','forum_category','other'),
 ('00000000-0000-0000-0000-000000000008','anonymous','Anonymous'),
 ('00000000-0000-0000-0000-00000000000b','service_actor','Core service');

-- storage_bucket: platform/storage_bucket.tsv (1 rows)
INSERT INTO public.storage_bucket (entity_id,allowed_mime,max_file_size,quota_bytes) VALUES
 ('00000000-0000-0000-0000-000000000001','{image/png,image/x-png,image/gif,image/jpeg,image/jpg,image/svg+xml,image/webp,image/avif,image/heic,image/heif,application/pdf,text/calendar}','5242880',NULL);

-- agent: platform/agent.tsv (1 rows)
INSERT INTO public.agent (id,entity_type,kind,listed,discovery_scope,status) VALUES
 ('00000000-0000-0000-0000-00000000000b','service_actor','service','false','direct_link','ready');

-- credential: platform/credential.tsv (0 rows)

-- entity_attribute: platform/entity_attribute.tsv (1 rows)
INSERT INTO public.entity_attribute (entity_id,attribute_type_id,value,updated_by) VALUES
 ('00000000-0000-0000-0000-000000000001',(SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='platform_settings'),'{"iframe_allowlist":[],"notificationEmailBlacklist":[]}','00000000-0000-0000-0000-00000000000b');

-- choice_set: attributes/choice_set.tsv (8 rows)
INSERT INTO public.choice_set (attribute_type_id,owner_entity_id,name,settings) VALUES
 ((SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='agent_initial_state'),'00000000-0000-0000-0000-000000000001','external','{}'),
 ((SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='agent_initial_state'),'00000000-0000-0000-0000-000000000001','none','{}'),
 ((SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='agent_initial_state'),'00000000-0000-0000-0000-000000000001','space','{}'),
 ((SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='assistant_capabilities'),DEFAULT,'default','{}'),
 ((SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='reaction'),'00000000-0000-0000-0000-000000000001','default','{}'),
 ((SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='search_categories'),'00000000-0000-0000-0000-000000000001','default','{}'),
 ((SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='sidebar_widget'),'00000000-0000-0000-0000-000000000001','default','{}'),
 ((SELECT a.id FROM public.attribute_type a WHERE a.namespace='core' AND a.name='event_type'),'00000000-0000-0000-0000-000000000001','default','{}');

-- choice: attributes/choice.tsv (48 rows)
INSERT INTO public.choice (choice_set_id,value,description,sort_order,settings,created_by) VALUES
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='agent_initial_state' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='external'),'ready',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='agent_initial_state' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='none'),'ready',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='agent_initial_state' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='space'),'initializing',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='reaction' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'heart',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='reaction' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'hugging-face',DEFAULT,'1','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='reaction' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'clapping-hands',DEFAULT,'2','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='reaction' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'light-bulb',DEFAULT,'3','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='reaction' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'bullseye',DEFAULT,'4','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='reaction' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'check-mark',DEFAULT,'5','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='reaction' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'rocket',DEFAULT,'6','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='search_categories' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'spaces',DEFAULT,'0','{"type_set":[{"kinds":["space"],"position":"any","entity_type":"space"}]}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='search_categories' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'collaboration-tools',DEFAULT,'1','{"type_set":[{"kinds":["text","document","cta","gallery","poll","contributors","spaces","form"],"position":"callout","entity_type":"post"}]}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='search_categories' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'framings',DEFAULT,'2','{"type_set":[{"kinds":["excalidraw","richtext","office_text","office_sheet","office_slides","office_drawing","pdf"],"position":"callout","entity_type":"document"}]}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='search_categories' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'contributions',DEFAULT,'3','{"type_set":[{"kinds":["text"],"position":"response","entity_type":"post"},{"kinds":["excalidraw","richtext","office_text","office_sheet","office_slides","office_drawing","pdf"],"position":"response","entity_type":"document"}]}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='search_categories' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'contributors',DEFAULT,'4','{"type_set":[{"kinds":[],"position":"any","entity_type":"user"},{"kinds":[],"position":"any","entity_type":"organization"}]}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='sidebar_widget' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'about',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='sidebar_widget' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'activity',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='sidebar_widget' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'addUser',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='sidebar_widget' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'applicationButton',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='sidebar_widget' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'community',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='sidebar_widget' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'contactLeads',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='sidebar_widget' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'createPost',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='sidebar_widget' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'createSubspace',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='sidebar_widget' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'events',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='sidebar_widget' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'guidelines',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='sidebar_widget' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'index',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='sidebar_widget' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'intent',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='sidebar_widget' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'search',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='sidebar_widget' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'subspaceLinks',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='sidebar_widget' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'updates',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='sidebar_widget' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'virtualContributors',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='event_type' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'event',DEFAULT,'0','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='event_type' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'deadline',DEFAULT,'1','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='event_type' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'meeting',DEFAULT,'2','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='event_type' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'milestone',DEFAULT,'3','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='event_type' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'training',DEFAULT,'4','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='event_type' AND s.owner_entity_id='00000000-0000-0000-0000-000000000001'::uuid AND s.name='default'),'other',DEFAULT,'5','{}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND s.name='default'),'analyze_whiteboard',DEFAULT,'0','{"display_name":"Analyze Whiteboard","kind":"READ"}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND s.name='default'),'list_whiteboards',DEFAULT,'1','{"display_name":"List Whiteboards","kind":"READ"}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND s.name='default'),'analyze_contributions',DEFAULT,'2','{"display_name":"Analyze Contributions","kind":"READ"}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND s.name='default'),'community_activity_summary',DEFAULT,'3','{"display_name":"Community Activity Summary","kind":"READ"}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND s.name='default'),'navigate_templates',DEFAULT,'4','{"display_name":"Navigate Templates","kind":"READ"}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND s.name='default'),'analyze_audit_log',DEFAULT,'5','{"display_name":"Analyze Audit Log","kind":"READ"}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND s.name='default'),'create_whiteboard',DEFAULT,'6','{"display_name":"Create Whiteboard","kind":"WRITE_ADDITIVE"}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND s.name='default'),'create_whiteboard_in_space',DEFAULT,'7','{"display_name":"Create Whiteboard In Space","kind":"WRITE_ADDITIVE"}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND s.name='default'),'edit_whiteboard_elements',DEFAULT,'8','{"display_name":"Edit Whiteboard Elements","kind":"WRITE_ADDITIVE"}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND s.name='default'),'import_whiteboard_scene',DEFAULT,'9','{"display_name":"Import Whiteboard Scene","kind":"WRITE_ADDITIVE"}','00000000-0000-0000-0000-00000000000b'),
 ((SELECT s.id FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id WHERE a.namespace='core' AND a.name='assistant_capabilities' AND s.owner_entity_id IS NULL AND s.name='default'),'search_content',DEFAULT,'10','{"display_name":"Search Content","kind":"READ"}','00000000-0000-0000-0000-00000000000b');

-- condition_group: rules/condition_group.tsv (102 rows)
INSERT INTO public.condition_group (id) VALUES
 (1),
 (2),
 (3),
 (4),
 (5),
 (6),
 (7),
 (8),
 (9),
 (10),
 (11),
 (12),
 (13),
 (14),
 (15),
 (16),
 (17),
 (18),
 (19),
 (20),
 (21),
 (22),
 (23),
 (24),
 (25),
 (26),
 (27),
 (28),
 (29),
 (30),
 (31),
 (32),
 (33),
 (34),
 (35),
 (36),
 (37),
 (38),
 (39),
 (40),
 (41),
 (42),
 (43),
 (44),
 (45),
 (46),
 (47),
 (48),
 (49),
 (50),
 (51),
 (52),
 (53),
 (54),
 (55),
 (56),
 (57),
 (58),
 (59),
 (60),
 (62),
 (63),
 (64),
 (65),
 (66),
 (67),
 (68),
 (69),
 (70),
 (71),
 (72),
 (73),
 (74),
 (75),
 (76),
 (77),
 (78),
 (79),
 (80),
 (81),
 (82),
 (83),
 (84),
 (85),
 (86),
 (87),
 (88),
 (89),
 (90),
 (91),
 (92),
 (93),
 (94),
 (95),
 (96),
 (97),
 (98),
 (99),
 (100),
 (101),
 (102),
 (103);

-- predicate: rules/predicate.tsv (237 rows)
INSERT INTO public.predicate (id,group_id,node,edge,fact,"values") VALUES
 (1,1,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'organization')::public.authz_scalar]),
 (2,2,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'post')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar]),
 (3,3,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (4,4,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (5,4,'self',DEFAULT,'allow_subspaces',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (6,5,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (7,5,'self',DEFAULT,'allow_subspaces',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (8,5,'self',DEFAULT,'inherit_membership',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (9,5,'self',DEFAULT,'parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'inherit')::public.authz_scalar]),
 (10,6,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar]),
 (11,7,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar]),
 (12,7,'self',DEFAULT,'parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'closed')::public.authz_scalar]),
 (13,8,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar]),
 (14,8,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (15,8,'self',DEFAULT,'parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'inherit')::public.authz_scalar]),
 (16,9,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar]),
 (17,9,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (18,9,'self',DEFAULT,'parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'closed')::public.authz_scalar]),
 (19,10,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (20,10,'self',DEFAULT,'parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'inherit')::public.authz_scalar]),
 (21,11,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (22,11,'self',DEFAULT,'parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'closed')::public.authz_scalar]),
 (23,12,'edge','auth_source','answer',ARRAY[ROW('string',NULL,NULL,'READ')::public.authz_scalar]),
 (24,12,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar]),
 (25,12,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (26,12,'self',DEFAULT,'parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'closed')::public.authz_scalar]),
 (27,13,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar]),
 (28,13,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar]),
 (29,13,'self',DEFAULT,'parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'closed')::public.authz_scalar]),
 (30,14,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar]),
 (31,14,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (32,14,'self',DEFAULT,'parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'inherit')::public.authz_scalar]),
 (33,15,'edge','root','allow_platform_support_as_admin',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (34,15,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (35,16,'edge','auth_source','answer',ARRAY[ROW('string',NULL,NULL,'READ')::public.authz_scalar]),
 (36,16,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar]),
 (37,16,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (38,17,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (39,17,'self',DEFAULT,'allow_callouts',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (40,18,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (41,18,'self',DEFAULT,'allow_callouts',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (42,18,'self',DEFAULT,'inherit_membership',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (43,18,'self',DEFAULT,'parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'inherit')::public.authz_scalar]),
 (44,19,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar]),
 (45,19,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (46,19,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'cta')::public.authz_scalar,ROW('string',NULL,NULL,'gallery')::public.authz_scalar,ROW('string',NULL,NULL,'poll')::public.authz_scalar,ROW('string',NULL,NULL,'contributors')::public.authz_scalar,ROW('string',NULL,NULL,'spaces')::public.authz_scalar,ROW('string',NULL,NULL,'form')::public.authz_scalar,ROW('string',NULL,NULL,'task_board')::public.authz_scalar]),
 (47,20,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar]),
 (48,20,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (49,20,'self',DEFAULT,'draft_filter',ARRAY[ROW('string',NULL,NULL,'published')::public.authz_scalar,ROW('string',NULL,NULL,'archived')::public.authz_scalar]),
 (50,20,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'cta')::public.authz_scalar,ROW('string',NULL,NULL,'gallery')::public.authz_scalar,ROW('string',NULL,NULL,'poll')::public.authz_scalar,ROW('string',NULL,NULL,'contributors')::public.authz_scalar,ROW('string',NULL,NULL,'spaces')::public.authz_scalar,ROW('string',NULL,NULL,'form')::public.authz_scalar,ROW('string',NULL,NULL,'task_board')::public.authz_scalar]),
 (51,21,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (52,21,'self',DEFAULT,'allow_callouts',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (53,21,'self',DEFAULT,'answer',ARRAY[ROW('string',NULL,NULL,'READ')::public.authz_scalar]),
 (54,21,'self',DEFAULT,'inherit_membership',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (55,21,'self',DEFAULT,'parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'inherit')::public.authz_scalar]),
 (56,22,'edge','auth_source','answer',ARRAY[ROW('string',NULL,NULL,'READ')::public.authz_scalar]),
 (57,22,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar]),
 (58,22,'edge','auth_source','inherit_membership',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (59,22,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (60,22,'self',DEFAULT,'draft_filter',ARRAY[ROW('string',NULL,NULL,'published')::public.authz_scalar,ROW('string',NULL,NULL,'archived')::public.authz_scalar]),
 (61,22,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'cta')::public.authz_scalar,ROW('string',NULL,NULL,'gallery')::public.authz_scalar,ROW('string',NULL,NULL,'poll')::public.authz_scalar,ROW('string',NULL,NULL,'contributors')::public.authz_scalar,ROW('string',NULL,NULL,'spaces')::public.authz_scalar,ROW('string',NULL,NULL,'form')::public.authz_scalar,ROW('string',NULL,NULL,'task_board')::public.authz_scalar]),
 (62,23,'edge','auth_source','answer',ARRAY[ROW('string',NULL,NULL,'READ')::public.authz_scalar]),
 (63,23,'edge','auth_source','inherit_membership',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (64,23,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (65,24,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar]),
 (66,24,'edge','root','allow_platform_support_as_admin',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (67,24,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (68,24,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'cta')::public.authz_scalar,ROW('string',NULL,NULL,'gallery')::public.authz_scalar,ROW('string',NULL,NULL,'poll')::public.authz_scalar,ROW('string',NULL,NULL,'contributors')::public.authz_scalar,ROW('string',NULL,NULL,'spaces')::public.authz_scalar,ROW('string',NULL,NULL,'form')::public.authz_scalar,ROW('string',NULL,NULL,'task_board')::public.authz_scalar]),
 (69,25,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'forum_category')::public.authz_scalar]),
 (70,26,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'forum_category')::public.authz_scalar]),
 (71,26,'self',DEFAULT,'discussion_privacy',ARRAY[ROW('string',NULL,NULL,'public')::public.authz_scalar]),
 (72,27,'self',DEFAULT,'who_may_read',ARRAY[ROW('string',NULL,NULL,'everyone')::public.authz_scalar]),
 (73,28,'self',DEFAULT,'who_may_read',ARRAY[ROW('string',NULL,NULL,'host_community')::public.authz_scalar]),
 (74,29,'edge','auth_source','who_may_read',ARRAY[ROW('string',NULL,NULL,'everyone')::public.authz_scalar]),
 (75,29,'self',DEFAULT,'contents_visible',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (76,30,'edge','auth_source','who_may_read',ARRAY[ROW('string',NULL,NULL,'host_community')::public.authz_scalar]),
 (77,30,'self',DEFAULT,'contents_visible',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (78,31,'edge','auth_source','who_may_read',ARRAY[ROW('string',NULL,NULL,'everyone')::public.authz_scalar]),
 (79,31,'self',DEFAULT,'contents_visible',ARRAY[ROW('boolean','false',NULL,NULL)::public.authz_scalar]),
 (80,32,'edge','auth_source','who_may_read',ARRAY[ROW('string',NULL,NULL,'host_community')::public.authz_scalar]),
 (81,32,'self',DEFAULT,'contents_visible',ARRAY[ROW('boolean','false',NULL,NULL)::public.authz_scalar]),
 (82,33,'edge','auth_source','who_may_read',ARRAY[ROW('string',NULL,NULL,'everyone')::public.authz_scalar]),
 (83,34,'edge','auth_source','who_may_read',ARRAY[ROW('string',NULL,NULL,'host_community')::public.authz_scalar]),
 (84,35,'edge','ancestors','entity_type',ARRAY[ROW('string',NULL,NULL,'template')::public.authz_scalar]),
 (85,36,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar]),
 (86,36,'self',DEFAULT,'parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'inherit')::public.authz_scalar]),
 (87,36,'edge','space_terminal','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar]),
 (88,37,'self',DEFAULT,'allow_callouts',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (89,38,'edge','root','allow_platform_support_as_admin',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (90,39,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar]),
 (91,39,'edge','root','allow_platform_support_as_admin',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (92,40,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar]),
 (93,40,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (94,40,'self',DEFAULT,'membership_policy',ARRAY[ROW('string',NULL,NULL,'applications')::public.authz_scalar]),
 (95,41,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar]),
 (96,41,'edge','combined_stop','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar]),
 (97,41,'self',DEFAULT,'membership_policy',ARRAY[ROW('string',NULL,NULL,'applications')::public.authz_scalar]),
 (98,42,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar]),
 (99,42,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (100,42,'self',DEFAULT,'membership_policy',ARRAY[ROW('string',NULL,NULL,'open')::public.authz_scalar]),
 (101,43,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar]),
 (102,43,'edge','combined_stop','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar]),
 (103,43,'self',DEFAULT,'membership_policy',ARRAY[ROW('string',NULL,NULL,'open')::public.authz_scalar]),
 (104,44,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar]),
 (105,44,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (106,45,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar]),
 (107,45,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'cta')::public.authz_scalar,ROW('string',NULL,NULL,'gallery')::public.authz_scalar,ROW('string',NULL,NULL,'poll')::public.authz_scalar,ROW('string',NULL,NULL,'contributors')::public.authz_scalar,ROW('string',NULL,NULL,'spaces')::public.authz_scalar,ROW('string',NULL,NULL,'task_board')::public.authz_scalar]),
 (108,46,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar]),
 (109,46,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'cta')::public.authz_scalar,ROW('string',NULL,NULL,'gallery')::public.authz_scalar,ROW('string',NULL,NULL,'poll')::public.authz_scalar,ROW('string',NULL,NULL,'contributors')::public.authz_scalar,ROW('string',NULL,NULL,'spaces')::public.authz_scalar,ROW('string',NULL,NULL,'form')::public.authz_scalar,ROW('string',NULL,NULL,'task_board')::public.authz_scalar]),
 (110,47,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar]),
 (111,47,'self',DEFAULT,'draft_filter',ARRAY[ROW('string',NULL,NULL,'draft')::public.authz_scalar]),
 (112,47,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'cta')::public.authz_scalar,ROW('string',NULL,NULL,'gallery')::public.authz_scalar,ROW('string',NULL,NULL,'poll')::public.authz_scalar,ROW('string',NULL,NULL,'contributors')::public.authz_scalar,ROW('string',NULL,NULL,'spaces')::public.authz_scalar,ROW('string',NULL,NULL,'form')::public.authz_scalar,ROW('string',NULL,NULL,'task_board')::public.authz_scalar]),
 (113,47,'edge','space_terminal','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar]),
 (114,48,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'post')::public.authz_scalar]),
 (115,48,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'link')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar]),
 (116,49,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'post')::public.authz_scalar]),
 (117,49,'edge','root','allow_platform_support_as_admin',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (118,49,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'link')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'task')::public.authz_scalar]),
 (119,50,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'post')::public.authz_scalar]),
 (120,51,'edge','content_terminal','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar]),
 (121,51,'edge','lineage','allow_guests',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (122,52,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar]),
 (123,52,'self',DEFAULT,'draft_filter',ARRAY[ROW('string',NULL,NULL,'published')::public.authz_scalar,ROW('string',NULL,NULL,'archived')::public.authz_scalar]),
 (124,52,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'cta')::public.authz_scalar,ROW('string',NULL,NULL,'gallery')::public.authz_scalar,ROW('string',NULL,NULL,'poll')::public.authz_scalar,ROW('string',NULL,NULL,'contributors')::public.authz_scalar,ROW('string',NULL,NULL,'spaces')::public.authz_scalar,ROW('string',NULL,NULL,'form')::public.authz_scalar,ROW('string',NULL,NULL,'task_board')::public.authz_scalar]),
 (125,53,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar]),
 (126,53,'self',DEFAULT,'draft_filter',ARRAY[ROW('string',NULL,NULL,'draft')::public.authz_scalar]),
 (127,53,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'cta')::public.authz_scalar,ROW('string',NULL,NULL,'gallery')::public.authz_scalar,ROW('string',NULL,NULL,'poll')::public.authz_scalar,ROW('string',NULL,NULL,'contributors')::public.authz_scalar,ROW('string',NULL,NULL,'spaces')::public.authz_scalar,ROW('string',NULL,NULL,'form')::public.authz_scalar,ROW('string',NULL,NULL,'task_board')::public.authz_scalar]),
 (128,53,'edge','space_terminal','entity_type',ARRAY[ROW('string',NULL,NULL,'template')::public.authz_scalar]),
 (129,54,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar]),
 (130,54,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'task_board')::public.authz_scalar]),
 (131,55,'self',DEFAULT,'content_update',ARRAY[ROW('string',NULL,NULL,'admins')::public.authz_scalar]),
 (132,56,'self',DEFAULT,'content_update',ARRAY[ROW('string',NULL,NULL,'contributors')::public.authz_scalar]),
 (133,57,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'messaging')::public.authz_scalar,ROW('string',NULL,NULL,'space')::public.authz_scalar]),
 (134,58,'edge','auth_source','comments_enabled',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (135,59,'edge','auth_source','answer',ARRAY[ROW('string',NULL,NULL,'READ')::public.authz_scalar]),
 (136,59,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar]),
 (137,59,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (138,59,'self',DEFAULT,'parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'registered')::public.authz_scalar]),
 (139,60,'edge','forum','entity_type',ARRAY[ROW('string',NULL,NULL,'forum')::public.authz_scalar]),
 (142,62,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar]),
 (143,62,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (144,63,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (145,63,'self',DEFAULT,'subspace_invites',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (146,64,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar]),
 (147,64,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (148,64,'self',DEFAULT,'membership_policy',ARRAY[ROW('string',NULL,NULL,'applications')::public.authz_scalar]),
 (149,65,'edge','auth_source','parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'inherit')::public.authz_scalar]),
 (150,65,'edge','auth_source','subspace_invites',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (151,65,'edge','combined_stop','parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'closed')::public.authz_scalar,ROW('string',NULL,NULL,'registered')::public.authz_scalar]),
 (152,65,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (153,65,'self',DEFAULT,'membership_policy',ARRAY[ROW('string',NULL,NULL,'applications')::public.authz_scalar]),
 (154,66,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar]),
 (155,66,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (156,66,'self',DEFAULT,'membership_policy',ARRAY[ROW('string',NULL,NULL,'open')::public.authz_scalar]),
 (157,67,'edge','auth_source','parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'inherit')::public.authz_scalar]),
 (158,67,'edge','auth_source','subspace_invites',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (159,67,'edge','combined_stop','parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'closed')::public.authz_scalar,ROW('string',NULL,NULL,'registered')::public.authz_scalar]),
 (160,67,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (161,67,'self',DEFAULT,'membership_policy',ARRAY[ROW('string',NULL,NULL,'open')::public.authz_scalar]),
 (162,68,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar]),
 (163,68,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (164,68,'self',DEFAULT,'draft_filter',ARRAY[ROW('string',NULL,NULL,'draft')::public.authz_scalar]),
 (165,68,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'cta')::public.authz_scalar,ROW('string',NULL,NULL,'gallery')::public.authz_scalar,ROW('string',NULL,NULL,'poll')::public.authz_scalar,ROW('string',NULL,NULL,'contributors')::public.authz_scalar,ROW('string',NULL,NULL,'spaces')::public.authz_scalar,ROW('string',NULL,NULL,'form')::public.authz_scalar,ROW('string',NULL,NULL,'task_board')::public.authz_scalar]),
 (166,69,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar]),
 (167,69,'edge','root','allow_platform_support_as_admin',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (168,69,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (169,69,'self',DEFAULT,'draft_filter',ARRAY[ROW('string',NULL,NULL,'draft')::public.authz_scalar]),
 (170,69,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'cta')::public.authz_scalar,ROW('string',NULL,NULL,'gallery')::public.authz_scalar,ROW('string',NULL,NULL,'poll')::public.authz_scalar,ROW('string',NULL,NULL,'contributors')::public.authz_scalar,ROW('string',NULL,NULL,'spaces')::public.authz_scalar,ROW('string',NULL,NULL,'form')::public.authz_scalar,ROW('string',NULL,NULL,'task_board')::public.authz_scalar]),
 (171,70,'edge','lineage','allow_guests',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (172,70,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (173,71,'edge','auth_source','response_readers',ARRAY[ROW('string',NULL,NULL,'admin')::public.authz_scalar,ROW('string',NULL,NULL,'member')::public.authz_scalar]),
 (174,71,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (175,72,'edge','auth_source','response_readers',ARRAY[ROW('string',NULL,NULL,'member')::public.authz_scalar]),
 (176,72,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (177,73,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'post')::public.authz_scalar]),
 (178,73,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'link')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'form_response')::public.authz_scalar]),
 (179,74,'self',DEFAULT,'parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'inherit')::public.authz_scalar]),
 (180,75,'self',DEFAULT,'parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'inherit')::public.authz_scalar]),
 (181,75,'self',DEFAULT,'subspace_invites',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (182,76,'self',DEFAULT,'entity_type',ARRAY[ROW('string',NULL,NULL,'organization')::public.authz_scalar,ROW('string',NULL,NULL,'user')::public.authz_scalar]),
 (183,77,'self',DEFAULT,'entity_type',ARRAY[ROW('string',NULL,NULL,'virtual_contributor')::public.authz_scalar,ROW('string',NULL,NULL,'innovation_pack')::public.authz_scalar,ROW('string',NULL,NULL,'innovation_hub')::public.authz_scalar]),
 (184,78,'self',DEFAULT,'entity_type',ARRAY[ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar]),
 (185,79,'self',DEFAULT,'entity_type',ARRAY[ROW('string',NULL,NULL,'virtual_contributor')::public.authz_scalar]),
 (186,80,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'membership_invitation')::public.authz_scalar]),
 (187,80,'self',DEFAULT,'lifecycle_state',ARRAY[ROW('string',NULL,NULL,'invited')::public.authz_scalar,ROW('string',NULL,NULL,'accepting')::public.authz_scalar]),
 (188,81,'self',DEFAULT,'entity_type',ARRAY[ROW('string',NULL,NULL,'organization')::public.authz_scalar]),
 (189,82,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar]),
 (190,82,'edge','root','allow_platform_support_as_admin',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (191,82,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (192,82,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'cta')::public.authz_scalar,ROW('string',NULL,NULL,'gallery')::public.authz_scalar,ROW('string',NULL,NULL,'poll')::public.authz_scalar,ROW('string',NULL,NULL,'contributors')::public.authz_scalar,ROW('string',NULL,NULL,'spaces')::public.authz_scalar,ROW('string',NULL,NULL,'form')::public.authz_scalar,ROW('string',NULL,NULL,'task_board')::public.authz_scalar]),
 (193,83,'self',DEFAULT,'entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'post')::public.authz_scalar,ROW('string',NULL,NULL,'room')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar]),
 (194,84,'edge','content_terminal','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar]),
 (195,84,'edge','lineage','allow_guests',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (196,84,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (197,85,'self',DEFAULT,'contact',ARRAY[ROW('string',NULL,NULL,'any_registered')::public.authz_scalar]),
 (198,86,'self',DEFAULT,'contact',ARRAY[ROW('string',NULL,NULL,'shares_space')::public.authz_scalar]),
 (199,87,'edge','auth_source','entity_kind',ARRAY[ROW('string',NULL,NULL,'task_board')::public.authz_scalar]),
 (200,88,'edge','auth_source','response_readers',ARRAY[ROW('string',NULL,NULL,'admin')::public.authz_scalar,ROW('string',NULL,NULL,'member')::public.authz_scalar]),
 (201,88,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (202,88,'edge','root','allow_platform_support_as_admin',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (203,89,'edge','auth_source','entity_kind',ARRAY[ROW('string',NULL,NULL,'form')::public.authz_scalar]),
 (204,90,'self',DEFAULT,'response_readers',ARRAY[ROW('string',NULL,NULL,'admin')::public.authz_scalar,ROW('string',NULL,NULL,'member')::public.authz_scalar]),
 (205,90,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (206,91,'self',DEFAULT,'response_readers',ARRAY[ROW('string',NULL,NULL,'member')::public.authz_scalar]),
 (207,91,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (208,92,'self',DEFAULT,'response_readers',ARRAY[ROW('string',NULL,NULL,'admin')::public.authz_scalar,ROW('string',NULL,NULL,'member')::public.authz_scalar]),
 (209,92,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (210,92,'edge','root','allow_platform_support_as_admin',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (211,93,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (212,93,'edge','auth_source','subspace_invites',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (213,94,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar]),
 (214,94,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (215,94,'self',DEFAULT,'parent_rights_policy',ARRAY[ROW('string',NULL,NULL,'inherit')::public.authz_scalar,ROW('string',NULL,NULL,'registered')::public.authz_scalar]),
 (216,95,'self',DEFAULT,'email_contact',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (217,89,'edge','platform_child','entity_type',ARRAY[ROW('string',NULL,NULL,'user')::public.authz_scalar,ROW('string',NULL,NULL,'organization')::public.authz_scalar,ROW('string',NULL,NULL,'service_actor')::public.authz_scalar,ROW('string',NULL,NULL,'guest')::public.authz_scalar,ROW('string',NULL,NULL,'parked_actor')::public.authz_scalar,ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar,ROW('string',NULL,NULL,'membership_request')::public.authz_scalar,ROW('string',NULL,NULL,'forum')::public.authz_scalar,ROW('string',NULL,NULL,'messaging')::public.authz_scalar,ROW('string',NULL,NULL,'ai_server')::public.authz_scalar,ROW('string',NULL,NULL,'licensing')::public.authz_scalar,ROW('string',NULL,NULL,'anonymous')::public.authz_scalar]),
 (218,7,'edge','platform_child','entity_type',ARRAY[ROW('string',NULL,NULL,'user')::public.authz_scalar,ROW('string',NULL,NULL,'organization')::public.authz_scalar,ROW('string',NULL,NULL,'service_actor')::public.authz_scalar,ROW('string',NULL,NULL,'guest')::public.authz_scalar,ROW('string',NULL,NULL,'parked_actor')::public.authz_scalar,ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar,ROW('string',NULL,NULL,'membership_request')::public.authz_scalar,ROW('string',NULL,NULL,'forum')::public.authz_scalar,ROW('string',NULL,NULL,'messaging')::public.authz_scalar,ROW('string',NULL,NULL,'ai_server')::public.authz_scalar,ROW('string',NULL,NULL,'licensing')::public.authz_scalar,ROW('string',NULL,NULL,'anonymous')::public.authz_scalar]),
 (219,73,'edge','platform_child','entity_type',ARRAY[ROW('string',NULL,NULL,'user')::public.authz_scalar,ROW('string',NULL,NULL,'organization')::public.authz_scalar,ROW('string',NULL,NULL,'service_actor')::public.authz_scalar,ROW('string',NULL,NULL,'guest')::public.authz_scalar,ROW('string',NULL,NULL,'parked_actor')::public.authz_scalar,ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar,ROW('string',NULL,NULL,'membership_request')::public.authz_scalar,ROW('string',NULL,NULL,'forum')::public.authz_scalar,ROW('string',NULL,NULL,'messaging')::public.authz_scalar,ROW('string',NULL,NULL,'ai_server')::public.authz_scalar,ROW('string',NULL,NULL,'licensing')::public.authz_scalar,ROW('string',NULL,NULL,'anonymous')::public.authz_scalar]),
 (220,45,'edge','platform_child','entity_type',ARRAY[ROW('string',NULL,NULL,'user')::public.authz_scalar,ROW('string',NULL,NULL,'organization')::public.authz_scalar,ROW('string',NULL,NULL,'service_actor')::public.authz_scalar,ROW('string',NULL,NULL,'guest')::public.authz_scalar,ROW('string',NULL,NULL,'parked_actor')::public.authz_scalar,ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar,ROW('string',NULL,NULL,'membership_request')::public.authz_scalar,ROW('string',NULL,NULL,'forum')::public.authz_scalar,ROW('string',NULL,NULL,'messaging')::public.authz_scalar,ROW('string',NULL,NULL,'ai_server')::public.authz_scalar,ROW('string',NULL,NULL,'licensing')::public.authz_scalar,ROW('string',NULL,NULL,'anonymous')::public.authz_scalar]),
 (221,50,'edge','platform_child','entity_type',ARRAY[ROW('string',NULL,NULL,'user')::public.authz_scalar,ROW('string',NULL,NULL,'organization')::public.authz_scalar,ROW('string',NULL,NULL,'service_actor')::public.authz_scalar,ROW('string',NULL,NULL,'guest')::public.authz_scalar,ROW('string',NULL,NULL,'parked_actor')::public.authz_scalar,ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar,ROW('string',NULL,NULL,'membership_request')::public.authz_scalar,ROW('string',NULL,NULL,'forum')::public.authz_scalar,ROW('string',NULL,NULL,'messaging')::public.authz_scalar,ROW('string',NULL,NULL,'ai_server')::public.authz_scalar,ROW('string',NULL,NULL,'licensing')::public.authz_scalar,ROW('string',NULL,NULL,'anonymous')::public.authz_scalar]),
 (222,96,'edge','platform_child','entity_type',ARRAY[ROW('string',NULL,NULL,'user')::public.authz_scalar,ROW('string',NULL,NULL,'organization')::public.authz_scalar,ROW('string',NULL,NULL,'service_actor')::public.authz_scalar,ROW('string',NULL,NULL,'guest')::public.authz_scalar,ROW('string',NULL,NULL,'parked_actor')::public.authz_scalar,ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar,ROW('string',NULL,NULL,'membership_request')::public.authz_scalar,ROW('string',NULL,NULL,'forum')::public.authz_scalar,ROW('string',NULL,NULL,'messaging')::public.authz_scalar,ROW('string',NULL,NULL,'ai_server')::public.authz_scalar,ROW('string',NULL,NULL,'licensing')::public.authz_scalar,ROW('string',NULL,NULL,'anonymous')::public.authz_scalar]),
 (223,97,'edge','auth_source','entity_kind',ARRAY[ROW('string',NULL,NULL,'task_board')::public.authz_scalar]),
 (224,97,'edge','platform_child','entity_type',ARRAY[ROW('string',NULL,NULL,'user')::public.authz_scalar,ROW('string',NULL,NULL,'organization')::public.authz_scalar,ROW('string',NULL,NULL,'service_actor')::public.authz_scalar,ROW('string',NULL,NULL,'guest')::public.authz_scalar,ROW('string',NULL,NULL,'parked_actor')::public.authz_scalar,ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar,ROW('string',NULL,NULL,'membership_request')::public.authz_scalar,ROW('string',NULL,NULL,'forum')::public.authz_scalar,ROW('string',NULL,NULL,'messaging')::public.authz_scalar,ROW('string',NULL,NULL,'ai_server')::public.authz_scalar,ROW('string',NULL,NULL,'licensing')::public.authz_scalar,ROW('string',NULL,NULL,'anonymous')::public.authz_scalar]),
 (225,98,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'post')::public.authz_scalar]),
 (226,98,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'link')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'task')::public.authz_scalar]),
 (227,98,'edge','platform_child','entity_type',ARRAY[ROW('string',NULL,NULL,'user')::public.authz_scalar,ROW('string',NULL,NULL,'organization')::public.authz_scalar,ROW('string',NULL,NULL,'service_actor')::public.authz_scalar,ROW('string',NULL,NULL,'guest')::public.authz_scalar,ROW('string',NULL,NULL,'parked_actor')::public.authz_scalar,ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar,ROW('string',NULL,NULL,'membership_request')::public.authz_scalar,ROW('string',NULL,NULL,'forum')::public.authz_scalar,ROW('string',NULL,NULL,'messaging')::public.authz_scalar,ROW('string',NULL,NULL,'ai_server')::public.authz_scalar,ROW('string',NULL,NULL,'licensing')::public.authz_scalar,ROW('string',NULL,NULL,'anonymous')::public.authz_scalar]),
 (228,99,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar]),
 (229,99,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'cta')::public.authz_scalar,ROW('string',NULL,NULL,'gallery')::public.authz_scalar,ROW('string',NULL,NULL,'poll')::public.authz_scalar,ROW('string',NULL,NULL,'contributors')::public.authz_scalar,ROW('string',NULL,NULL,'spaces')::public.authz_scalar,ROW('string',NULL,NULL,'form')::public.authz_scalar,ROW('string',NULL,NULL,'task_board')::public.authz_scalar]),
 (230,99,'edge','platform_child','entity_type',ARRAY[ROW('string',NULL,NULL,'user')::public.authz_scalar,ROW('string',NULL,NULL,'organization')::public.authz_scalar,ROW('string',NULL,NULL,'service_actor')::public.authz_scalar,ROW('string',NULL,NULL,'guest')::public.authz_scalar,ROW('string',NULL,NULL,'parked_actor')::public.authz_scalar,ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar,ROW('string',NULL,NULL,'membership_request')::public.authz_scalar,ROW('string',NULL,NULL,'forum')::public.authz_scalar,ROW('string',NULL,NULL,'messaging')::public.authz_scalar,ROW('string',NULL,NULL,'ai_server')::public.authz_scalar,ROW('string',NULL,NULL,'licensing')::public.authz_scalar,ROW('string',NULL,NULL,'anonymous')::public.authz_scalar]),
 (231,100,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'organization')::public.authz_scalar]),
 (232,100,'self',DEFAULT,'lifecycle_state',ARRAY[ROW('string',NULL,NULL,'invited')::public.authz_scalar]),
 (233,101,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar]),
 (234,46,'edge','space_terminal','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar]),
 (235,82,'edge','space_terminal','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar]),
 (236,102,'edge','root','allow_platform_support_as_admin',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (237,102,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (238,102,'edge','space_terminal','entity_type',ARRAY[ROW('string',NULL,NULL,'platform')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar]),
 (239,103,'self',DEFAULT,'entity_kind',ARRAY[ROW('string',NULL,NULL,'group')::public.authz_scalar]);

-- criterion: rules/criterion.tsv (56 rows)
INSERT INTO public.criterion (id,subject_match,relation,audience,mode,resource,edge,resource_type,view,condition) VALUES
 (1,'held','content-full-access',DEFAULT,'exact','00000000-0000-0000-0000-000000000001',DEFAULT,'platform','direct',DEFAULT),
 (2,'held','operations-admin',DEFAULT,'exact','00000000-0000-0000-0000-000000000001',DEFAULT,'platform','direct',DEFAULT),
 (3,'held','users-admin',DEFAULT,'exact','00000000-0000-0000-0000-000000000001',DEFAULT,'platform','direct',DEFAULT),
 (4,'held','license-manager',DEFAULT,'exact','00000000-0000-0000-0000-000000000001',DEFAULT,'platform','direct',DEFAULT),
 (5,'held','spaces-reader',DEFAULT,'exact','00000000-0000-0000-0000-000000000001',DEFAULT,'platform','direct',DEFAULT),
 (6,'held','resource-admin',DEFAULT,'exact','00000000-0000-0000-0000-000000000001',DEFAULT,'platform','direct',DEFAULT),
 (7,'held','support',DEFAULT,'exact','00000000-0000-0000-0000-000000000001',DEFAULT,'platform','direct',DEFAULT),
 (8,'held','settings-admin',DEFAULT,'exact','00000000-0000-0000-0000-000000000001',DEFAULT,'platform','direct',DEFAULT),
 (9,'held','audit-reader',DEFAULT,'exact','00000000-0000-0000-0000-000000000001',DEFAULT,'platform','direct',DEFAULT),
 (10,'held','roles-admin',DEFAULT,'exact','00000000-0000-0000-0000-000000000001',DEFAULT,'platform','direct',DEFAULT),
 (11,'held','feature-organization-creator',DEFAULT,'exact','00000000-0000-0000-0000-000000000001',DEFAULT,'platform','direct',DEFAULT),
 (12,'held','feature-virtual-assistant',DEFAULT,'exact','00000000-0000-0000-0000-000000000001',DEFAULT,'platform','direct',DEFAULT),
 (13,'audience',DEFAULT,'registered',DEFAULT,DEFAULT,DEFAULT,DEFAULT,'direct',DEFAULT),
 (14,'audience',DEFAULT,'anonymous',DEFAULT,DEFAULT,DEFAULT,DEFAULT,'direct',DEFAULT),
 (15,'identity',DEFAULT,DEFAULT,'any',DEFAULT,DEFAULT,'guest','direct',DEFAULT),
 (16,'held','admin',DEFAULT,'self',DEFAULT,DEFAULT,DEFAULT,'direct',DEFAULT),
 (17,'held','member',DEFAULT,'self',DEFAULT,DEFAULT,DEFAULT,'direct',DEFAULT),
 (18,'held','owner',DEFAULT,'self',DEFAULT,DEFAULT,DEFAULT,'direct',DEFAULT),
 (19,'held','associate',DEFAULT,'self',DEFAULT,DEFAULT,DEFAULT,'direct',DEFAULT),
 (20,'held','invitee',DEFAULT,'self',DEFAULT,DEFAULT,DEFAULT,'direct',DEFAULT),
 (21,'held','inviter',DEFAULT,'self',DEFAULT,DEFAULT,DEFAULT,'direct',DEFAULT),
 (22,'held','guest-contributor',DEFAULT,'self',DEFAULT,DEFAULT,DEFAULT,'direct',DEFAULT),
 (23,'held','admin',DEFAULT,'edge',DEFAULT,'auth_source','space','direct',DEFAULT),
 (24,'held','member',DEFAULT,'edge',DEFAULT,'auth_source','space','direct',DEFAULT),
 (25,'held','admin',DEFAULT,'edge',DEFAULT,'parent_spaces','space','direct',DEFAULT),
 (26,'held','member',DEFAULT,'edge',DEFAULT,'parent_spaces','space','direct',DEFAULT),
 (27,'held','member',DEFAULT,'edge',DEFAULT,'visibility_parent_alternatives','space','direct',DEFAULT),
 (28,'held','member',DEFAULT,'edge',DEFAULT,'combined_stop','space','direct',DEFAULT),
 (29,'held','member',DEFAULT,'edge',DEFAULT,'host_community','space','direct',DEFAULT),
 (30,'held','admin',DEFAULT,'edge',DEFAULT,'host','account','direct',DEFAULT),
 (31,'held','admin',DEFAULT,'edge',DEFAULT,'account','account','direct',DEFAULT),
 (32,'held','admin',DEFAULT,'edge',DEFAULT,'invitation_account','account','direct',DEFAULT),
 (33,'held','admin',DEFAULT,'edge',DEFAULT,'invited_account','account','direct',DEFAULT),
 (34,'held','owner',DEFAULT,'edge',DEFAULT,'applicant','user','direct',DEFAULT),
 (35,'held','associate',DEFAULT,'edge',DEFAULT,'trusted_org','organization','direct',DEFAULT),
 (36,'held','admin',DEFAULT,'edge',DEFAULT,'member_space','space','direct',DEFAULT),
 (37,'held','admin',DEFAULT,'edge',DEFAULT,'associate_org','organization','direct',DEFAULT),
 (38,'identity',DEFAULT,DEFAULT,'edge',DEFAULT,'creator',DEFAULT,'direct',DEFAULT),
 (39,'audience',DEFAULT,'registered',DEFAULT,DEFAULT,DEFAULT,DEFAULT,'direct',DEFAULT),
 (40,'held','content-full-access',DEFAULT,'exact','00000000-0000-0000-0000-000000000001',DEFAULT,'platform','direct',DEFAULT),
 (41,'identity',DEFAULT,DEFAULT,'self',DEFAULT,DEFAULT,DEFAULT,'direct',DEFAULT),
 (42,'held','admin',DEFAULT,'edge',DEFAULT,'space','space','direct',DEFAULT),
 (43,'held','member',DEFAULT,'edge',DEFAULT,'space','space','direct',DEFAULT),
 (44,'held','member',DEFAULT,'edge',DEFAULT,'member_space','space','direct',DEFAULT),
 (45,'held','lead',DEFAULT,'edge',DEFAULT,'member_space','space','direct',DEFAULT),
 (46,'held','member',DEFAULT,'edge',DEFAULT,'lead_space','space','direct',DEFAULT),
 (47,'held','lead',DEFAULT,'edge',DEFAULT,'lead_space','space','direct',DEFAULT),
 (48,'held','admin',DEFAULT,'edge',DEFAULT,'lead_space','space','direct',DEFAULT),
 (49,'held','member',DEFAULT,'edge',DEFAULT,'hosted_space','space','direct',DEFAULT),
 (50,'held','lead',DEFAULT,'edge',DEFAULT,'hosted_space','space','direct',DEFAULT),
 (51,'held','admin',DEFAULT,'edge',DEFAULT,'hosted_space','space','direct',DEFAULT),
 (52,'held','admin',DEFAULT,'edge',DEFAULT,'ancestors','space','direct',DEFAULT),
 (53,'held','inviter',DEFAULT,'edge',DEFAULT,'auth_source','space','direct',DEFAULT),
 (54,'held','lead',DEFAULT,'self',DEFAULT,DEFAULT,DEFAULT,'direct',DEFAULT),
 (55,'held','feature-beta-tester',DEFAULT,'exact','00000000-0000-0000-0000-000000000001',DEFAULT,'platform','direct',DEFAULT),
 (56,'held','feature-vc-campaign',DEFAULT,'exact','00000000-0000-0000-0000-000000000001',DEFAULT,'platform','direct',DEFAULT);

-- criterion_requirement: rules/criterion_requirement.tsv (2 rows)
INSERT INTO public.criterion_requirement (criterion,required) VALUES
 (39,7),
 (40,7);

-- grant_rule: rules/grant_rule.tsv (409 rows)
INSERT INTO public.grant_rule (id,target_type,target_kind,target_id,criterion,privilege,cascade,condition) VALUES
 (1,'user',DEFAULT,DEFAULT,1,'CREATE','true',DEFAULT),
 (2,'user',DEFAULT,DEFAULT,1,'READ','true',DEFAULT),
 (3,'user',DEFAULT,DEFAULT,1,'UPDATE','true',DEFAULT),
 (4,'user',DEFAULT,DEFAULT,1,'DELETE','true',DEFAULT),
 (5,'user',DEFAULT,DEFAULT,1,'PLATFORM_CONTENT_FULL_ACCESS','true',DEFAULT),
 (6,'user',DEFAULT,DEFAULT,3,'PLATFORM_USERS_ADMIN','false',DEFAULT),
 (7,'user',DEFAULT,DEFAULT,13,'READ','true',DEFAULT),
 (8,'user',DEFAULT,DEFAULT,18,'CREATE','true',DEFAULT),
 (9,'user',DEFAULT,DEFAULT,18,'READ','true',DEFAULT),
 (10,'user',DEFAULT,DEFAULT,18,'UPDATE','true',DEFAULT),
 (11,'user',DEFAULT,DEFAULT,18,'DELETE','true',DEFAULT),
 (12,'user',DEFAULT,DEFAULT,18,'UPDATE_NAMEID','true',DEFAULT),
 (13,'user',DEFAULT,DEFAULT,3,'READ','true',DEFAULT),
 (14,'user',DEFAULT,DEFAULT,3,'READ_USER_SETTINGS','true',DEFAULT),
 (15,'user',DEFAULT,DEFAULT,3,'READ_USER_PII','true',DEFAULT),
 (16,'user',DEFAULT,DEFAULT,18,'READ_USER_PII','true',DEFAULT),
 (17,'user',DEFAULT,DEFAULT,36,'READ_USER_PII','true',DEFAULT),
 (18,'user',DEFAULT,DEFAULT,37,'READ_USER_PII','true',DEFAULT),
 (19,'user',DEFAULT,DEFAULT,14,'READ_META','false',DEFAULT),
 (20,'account',DEFAULT,DEFAULT,1,'CREATE','true',DEFAULT),
 (21,'account',DEFAULT,DEFAULT,1,'READ','true',DEFAULT),
 (22,'account',DEFAULT,DEFAULT,1,'UPDATE','true',DEFAULT),
 (23,'account',DEFAULT,DEFAULT,1,'DELETE','true',DEFAULT),
 (24,'account',DEFAULT,DEFAULT,1,'PLATFORM_CONTENT_FULL_ACCESS','true',DEFAULT),
 (25,'account',DEFAULT,DEFAULT,14,'READ','true',DEFAULT),
 (26,'account',DEFAULT,DEFAULT,1,'CREATE_SPACE','false',DEFAULT),
 (27,'account',DEFAULT,DEFAULT,1,'CREATE_INNOVATION_HUB','false',DEFAULT),
 (28,'account',DEFAULT,DEFAULT,1,'CREATE_INNOVATION_PACK','false',DEFAULT),
 (29,'account',DEFAULT,DEFAULT,1,'CREATE_VIRTUAL','false',DEFAULT),
 (30,'account',DEFAULT,DEFAULT,4,'CREATE_INNOVATION_HUB','false',DEFAULT),
 (31,'account',DEFAULT,DEFAULT,4,'ACCOUNT_LICENSE_MANAGE','false',DEFAULT),
 (32,'account',DEFAULT,DEFAULT,5,'READ','true',DEFAULT),
 (33,'account',DEFAULT,DEFAULT,6,'READ','false',DEFAULT),
 (34,'account',DEFAULT,DEFAULT,6,'TRANSFER_RESOURCE_OFFER','false',DEFAULT),
 (35,'account',DEFAULT,DEFAULT,6,'TRANSFER_RESOURCE_ACCEPT','false',DEFAULT),
 (36,'account',DEFAULT,DEFAULT,16,'TRANSFER_RESOURCE_OFFER','false',DEFAULT),
 (37,'account',DEFAULT,DEFAULT,16,'TRANSFER_RESOURCE_ACCEPT','false',DEFAULT),
 (38,'account',DEFAULT,DEFAULT,16,'CREATE_SPACE','false',DEFAULT),
 (39,'account',DEFAULT,DEFAULT,16,'CREATE_VIRTUAL','false',DEFAULT),
 (40,'account',DEFAULT,DEFAULT,16,'CREATE_INNOVATION_PACK','false',DEFAULT),
 (41,'account',DEFAULT,DEFAULT,16,'CREATE','true',DEFAULT),
 (42,'account',DEFAULT,DEFAULT,16,'READ','true',DEFAULT),
 (43,'account',DEFAULT,DEFAULT,16,'UPDATE','true',DEFAULT),
 (44,'account',DEFAULT,DEFAULT,16,'DELETE','true',DEFAULT),
 (45,'account',DEFAULT,DEFAULT,7,'PLATFORM_SUPPORT_ORG_RESOURCES','true',1),
 (46,'organization',DEFAULT,DEFAULT,1,'CREATE','true',DEFAULT),
 (47,'organization',DEFAULT,DEFAULT,1,'READ','true',DEFAULT),
 (48,'organization',DEFAULT,DEFAULT,1,'UPDATE','true',DEFAULT),
 (49,'organization',DEFAULT,DEFAULT,1,'DELETE','true',DEFAULT),
 (50,'organization',DEFAULT,DEFAULT,1,'PLATFORM_CONTENT_FULL_ACCESS','true',DEFAULT),
 (51,'organization',DEFAULT,DEFAULT,13,'READ','true',DEFAULT),
 (52,'organization',DEFAULT,DEFAULT,19,'READ','true',DEFAULT),
 (53,'organization',DEFAULT,DEFAULT,16,'READ','true',DEFAULT),
 (54,'organization',DEFAULT,DEFAULT,16,'GRANT','true',DEFAULT),
 (55,'organization',DEFAULT,DEFAULT,16,'CREATE','true',DEFAULT),
 (56,'organization',DEFAULT,DEFAULT,16,'UPDATE','true',DEFAULT),
 (57,'organization',DEFAULT,DEFAULT,16,'DELETE','true',DEFAULT),
 (58,'organization',DEFAULT,DEFAULT,16,'UPDATE_NAMEID','true',DEFAULT),
 (59,'organization',DEFAULT,DEFAULT,18,'READ','true',DEFAULT),
 (60,'organization',DEFAULT,DEFAULT,18,'GRANT','true',DEFAULT),
 (61,'organization',DEFAULT,DEFAULT,18,'CREATE','true',DEFAULT),
 (62,'organization',DEFAULT,DEFAULT,18,'UPDATE','true',DEFAULT),
 (63,'organization',DEFAULT,DEFAULT,18,'DELETE','true',DEFAULT),
 (64,'organization',DEFAULT,DEFAULT,18,'UPDATE_NAMEID','true',DEFAULT),
 (65,'organization',DEFAULT,DEFAULT,7,'DELETE_ORGANIZATION','false',DEFAULT),
 (66,'organization',DEFAULT,DEFAULT,7,'READ','false',DEFAULT),
 (67,'organization',DEFAULT,DEFAULT,7,'REQUEST_ORGANIZATION_VERIFICATION','false',DEFAULT),
 (68,'organization',DEFAULT,DEFAULT,7,'VERIFY_ORGANIZATION','false',DEFAULT),
 (69,'organization',DEFAULT,DEFAULT,31,'READ','false',DEFAULT),
 (70,'organization',DEFAULT,DEFAULT,31,'REQUEST_ORGANIZATION_VERIFICATION','false',DEFAULT),
 (71,'space',DEFAULT,DEFAULT,16,'CREATE','true',3),
 (72,'space',DEFAULT,DEFAULT,16,'READ','true',3),
 (73,'space',DEFAULT,DEFAULT,16,'UPDATE','true',3),
 (74,'space',DEFAULT,DEFAULT,16,'DELETE','true',3),
 (75,'space',DEFAULT,DEFAULT,16,'GRANT','true',3),
 (76,'space',DEFAULT,DEFAULT,16,'UPDATE_NAMEID','false',3),
 (77,'space',DEFAULT,DEFAULT,25,'CREATE','true',3),
 (78,'space',DEFAULT,DEFAULT,25,'READ','true',3),
 (79,'space',DEFAULT,DEFAULT,25,'UPDATE','true',3),
 (80,'space',DEFAULT,DEFAULT,25,'DELETE','true',3),
 (81,'space',DEFAULT,DEFAULT,25,'GRANT','true',3),
 (82,'space',DEFAULT,DEFAULT,25,'UPDATE_NAMEID','false',3),
 (83,'space',DEFAULT,DEFAULT,17,'READ','true',3),
 (84,'space',DEFAULT,DEFAULT,23,'DELETE','false',3),
 (85,'space',DEFAULT,DEFAULT,17,'CREATE_SUBSPACE','false',4),
 (86,'space',DEFAULT,DEFAULT,24,'CREATE_SUBSPACE','false',5),
 (87,'space',DEFAULT,DEFAULT,1,'CREATE','true',6),
 (88,'space',DEFAULT,DEFAULT,1,'READ','true',6),
 (89,'space',DEFAULT,DEFAULT,1,'UPDATE','true',6),
 (90,'space',DEFAULT,DEFAULT,1,'DELETE','true',6),
 (91,'space',DEFAULT,DEFAULT,1,'PLATFORM_CONTENT_FULL_ACCESS','true',6),
 (92,'space',DEFAULT,DEFAULT,4,'ACCOUNT_LICENSE_MANAGE','false',6),
 (93,'space',DEFAULT,DEFAULT,1,'CREATE','true',7),
 (94,'space',DEFAULT,DEFAULT,1,'READ','true',7),
 (95,'space',DEFAULT,DEFAULT,1,'UPDATE','true',7),
 (96,'space',DEFAULT,DEFAULT,1,'DELETE','true',7),
 (97,'space',DEFAULT,DEFAULT,1,'PLATFORM_CONTENT_FULL_ACCESS','true',7),
 (98,'space',DEFAULT,DEFAULT,4,'ACCOUNT_LICENSE_MANAGE','false',7),
 (99,'space',DEFAULT,DEFAULT,30,'READ_LICENSE','false',6),
 (100,'space',DEFAULT,DEFAULT,30,'READ_META','false',6),
 (101,'space',DEFAULT,DEFAULT,30,'READ','true',8),
 (102,'space',DEFAULT,DEFAULT,20,'READ','true',10),
 (103,'space',DEFAULT,DEFAULT,32,'READ','true',10),
 (104,'space',DEFAULT,DEFAULT,24,'READ','true',10),
 (105,'space',DEFAULT,DEFAULT,27,'READ','true',10),
 (106,'space',DEFAULT,DEFAULT,14,'READ_META','false',44),
 (107,'space',DEFAULT,DEFAULT,14,'READ','true',8),
 (108,'space',DEFAULT,DEFAULT,15,'READ_META','false',44),
 (109,'space',DEFAULT,DEFAULT,15,'READ','true',8),
 (110,'space',DEFAULT,DEFAULT,13,'READ','true',94),
 (111,'space',DEFAULT,DEFAULT,4,'READ_META','false',6),
 (112,'space',DEFAULT,DEFAULT,4,'READ','true',8),
 (113,'space',DEFAULT,DEFAULT,4,'READ_LICENSE','false',6),
 (114,'space',DEFAULT,DEFAULT,6,'READ','false',6),
 (115,'space',DEFAULT,DEFAULT,6,'READ','false',7),
 (116,'space',DEFAULT,DEFAULT,6,'READ','false',14),
 (117,'space',DEFAULT,DEFAULT,5,'READ','true',6),
 (118,'space',DEFAULT,DEFAULT,5,'READ','true',7),
 (119,'space',DEFAULT,DEFAULT,7,'CREATE','true',15),
 (120,'space',DEFAULT,DEFAULT,7,'READ','true',15),
 (121,'space',DEFAULT,DEFAULT,7,'UPDATE','true',15),
 (122,'space',DEFAULT,DEFAULT,7,'DELETE','true',15),
 (123,'space',DEFAULT,DEFAULT,7,'GRANT','true',15),
 (124,'space',DEFAULT,DEFAULT,20,'READ_META','false',3),
 (125,'space',DEFAULT,DEFAULT,32,'READ_META','false',3),
 (126,'space',DEFAULT,DEFAULT,24,'READ_META','false',3),
 (127,'space',DEFAULT,DEFAULT,27,'READ_META','false',3),
 (128,'space',DEFAULT,DEFAULT,6,'READ_META','false',96),
 (129,'space',DEFAULT,DEFAULT,14,'READ_META','false',16),
 (130,'space',DEFAULT,DEFAULT,15,'READ_META','false',16),
 (131,'space',DEFAULT,DEFAULT,13,'READ_META','false',16),
 (132,'space',DEFAULT,DEFAULT,17,'FILE_UPLOAD','false',17),
 (133,'space',DEFAULT,DEFAULT,24,'FILE_UPLOAD','false',18),
 (135,'space',DEFAULT,DEFAULT,16,'UPDATE_INNOVATION_FLOW','false',3),
 (136,'post',DEFAULT,DEFAULT,23,'UPDATE','true',19),
 (137,'post','event',DEFAULT,23,'UPDATE','true',3),
 (138,'space',DEFAULT,DEFAULT,17,'CONTRIBUTE','false',3),
 (139,'post',DEFAULT,DEFAULT,24,'CONTRIBUTE','true',20),
 (140,'post','event',DEFAULT,24,'CONTRIBUTE','true',3),
 (141,'space',DEFAULT,DEFAULT,27,'CREATE_CALLOUT','false',21),
 (142,'post',DEFAULT,DEFAULT,27,'CONTRIBUTE','true',22),
 (143,'post','event',DEFAULT,27,'CONTRIBUTE','true',23),
 (144,'space',DEFAULT,DEFAULT,7,'UPDATE_INNOVATION_FLOW','false',15),
 (145,'post',DEFAULT,DEFAULT,7,'UPDATE','true',24),
 (146,'post','event',DEFAULT,7,'UPDATE','true',15),
 (147,'space',DEFAULT,DEFAULT,7,'CONTRIBUTE','false',102),
 (148,'post',DEFAULT,DEFAULT,7,'CONTRIBUTE','true',82),
 (149,'post','event',DEFAULT,7,'CONTRIBUTE','true',102),
 (150,'space',DEFAULT,DEFAULT,6,'TRANSFER_RESOURCE_OFFER','false',96),
 (151,'knowledge_base',DEFAULT,DEFAULT,6,'TRANSFER_RESOURCE_OFFER','false',DEFAULT),
 (152,'space',DEFAULT,DEFAULT,6,'TRANSFER_RESOURCE_ACCEPT','false',96),
 (153,'knowledge_base',DEFAULT,DEFAULT,6,'TRANSFER_RESOURCE_ACCEPT','false',DEFAULT),
 (154,'platform',DEFAULT,DEFAULT,1,'CREATE','true',DEFAULT),
 (155,'platform',DEFAULT,DEFAULT,1,'READ','true',DEFAULT),
 (156,'platform',DEFAULT,DEFAULT,1,'UPDATE','true',DEFAULT),
 (157,'platform',DEFAULT,DEFAULT,1,'DELETE','true',DEFAULT),
 (158,'platform',DEFAULT,DEFAULT,1,'PLATFORM_CONTENT_FULL_ACCESS','true',DEFAULT),
 (159,'platform',DEFAULT,DEFAULT,2,'PLATFORM_OPERATIONS_ADMIN','false',DEFAULT),
 (160,'platform',DEFAULT,DEFAULT,8,'PLATFORM_SETTINGS_ADMIN','false',DEFAULT),
 (161,'platform',DEFAULT,DEFAULT,9,'PLATFORM_AUDIT_READ','false',DEFAULT),
 (162,'platform',DEFAULT,DEFAULT,10,'SET_SERVICE_PROFILE','false',DEFAULT),
 (163,'platform',DEFAULT,DEFAULT,3,'PLATFORM_USERS_ADMIN','false',DEFAULT),
 (164,'platform',DEFAULT,DEFAULT,7,'PLATFORM_SUPPORT_LISTS_READ','false',DEFAULT),
 (165,'platform',DEFAULT,DEFAULT,7,'CREATE_ORGANIZATION','false',DEFAULT),
 (166,'platform',DEFAULT,DEFAULT,4,'PLATFORM_LICENSING_LISTS_READ','false',DEFAULT),
 (167,'platform',DEFAULT,DEFAULT,13,'READ_USERS','false',DEFAULT),
 (168,'platform',DEFAULT,DEFAULT,13,'ACCESS_INTERACTIVE_GUIDANCE','false',DEFAULT),
 (169,'platform',DEFAULT,DEFAULT,11,'CREATE_ORGANIZATION','false',DEFAULT),
 (170,'platform',DEFAULT,DEFAULT,12,'ACCESS_VIRTUAL_ASSISTANT','false',DEFAULT),
 (171,'platform',DEFAULT,DEFAULT,7,'PLATFORM_FORUM_MANAGE','true',DEFAULT),
 (172,'platform',DEFAULT,DEFAULT,13,'FILE_UPLOAD','false',DEFAULT),
 (173,'platform',DEFAULT,DEFAULT,10,'PLATFORM_ROLES_ASSIGN','false',DEFAULT),
 (174,'platform',DEFAULT,DEFAULT,10,'FEATURE_ROLE_ASSIGN','false',DEFAULT),
 (175,'platform',DEFAULT,DEFAULT,10,'PLATFORM_ROLE_HOLDERS_READ','false',DEFAULT),
 (176,'platform',DEFAULT,DEFAULT,3,'FEATURE_ROLE_ASSIGN','false',DEFAULT),
 (177,'platform',DEFAULT,DEFAULT,3,'FEATURE_ROLE_HOLDERS_READ','false',DEFAULT),
 (178,'platform',DEFAULT,DEFAULT,9,'PLATFORM_ROLE_HOLDERS_READ','false',DEFAULT),
 (179,'licensing',DEFAULT,DEFAULT,13,'READ','true',DEFAULT),
 (180,'licensing',DEFAULT,DEFAULT,8,'CREATE','true',DEFAULT),
 (181,'licensing',DEFAULT,DEFAULT,8,'READ','true',DEFAULT),
 (182,'licensing',DEFAULT,DEFAULT,8,'UPDATE','true',DEFAULT),
 (183,'licensing',DEFAULT,DEFAULT,8,'DELETE','true',DEFAULT),
 (184,'licensing',DEFAULT,DEFAULT,4,'GRANT','true',DEFAULT),
 (185,'messaging',DEFAULT,DEFAULT,13,'CREATE','false',DEFAULT),
 (186,'ai_server',DEFAULT,DEFAULT,1,'CREATE','true',DEFAULT),
 (187,'ai_server',DEFAULT,DEFAULT,1,'READ','true',DEFAULT),
 (188,'ai_server',DEFAULT,DEFAULT,1,'UPDATE','true',DEFAULT),
 (189,'ai_server',DEFAULT,DEFAULT,1,'DELETE','true',DEFAULT),
 (190,'ai_server',DEFAULT,DEFAULT,2,'CREATE','false',DEFAULT),
 (191,'forum',DEFAULT,DEFAULT,14,'READ','true',DEFAULT),
 (192,'forum',DEFAULT,DEFAULT,13,'CONTRIBUTE','true',DEFAULT),
 (193,'post',DEFAULT,DEFAULT,7,'UPDATE','false',25),
 (194,'post',DEFAULT,DEFAULT,7,'PLATFORM_FORUM_MANAGE','false',25),
 (195,'post',DEFAULT,DEFAULT,14,'READ','true',26),
 (196,'forum_category',DEFAULT,'00000000-0000-0000-0000-000000000030',39,'CREATE','false',DEFAULT),
 (197,'forum_category',DEFAULT,'00000000-0000-0000-0000-000000000030',40,'CREATE','false',DEFAULT),
 (198,'forum_category',DEFAULT,'00000000-0000-0000-0000-000000000031',39,'CREATE','false',DEFAULT),
 (199,'forum_category',DEFAULT,'00000000-0000-0000-0000-000000000031',40,'CREATE','false',DEFAULT),
 (200,'forum_category',DEFAULT,'00000000-0000-0000-0000-000000000032',13,'CREATE','false',DEFAULT),
 (201,'forum_category',DEFAULT,'00000000-0000-0000-0000-000000000032',1,'CREATE','false',DEFAULT),
 (202,'forum_category',DEFAULT,'00000000-0000-0000-0000-000000000033',13,'CREATE','false',DEFAULT),
 (203,'forum_category',DEFAULT,'00000000-0000-0000-0000-000000000033',1,'CREATE','false',DEFAULT),
 (204,'forum_category',DEFAULT,'00000000-0000-0000-0000-000000000034',13,'CREATE','false',DEFAULT),
 (205,'forum_category',DEFAULT,'00000000-0000-0000-0000-000000000034',1,'CREATE','false',DEFAULT),
 (206,'forum_category',DEFAULT,'00000000-0000-0000-0000-000000000035',13,'CREATE','false',DEFAULT),
 (207,'forum_category',DEFAULT,'00000000-0000-0000-0000-000000000035',1,'CREATE','false',DEFAULT),
 (208,'forum_category',DEFAULT,'00000000-0000-0000-0000-000000000036',13,'CREATE','false',DEFAULT),
 (209,'forum_category',DEFAULT,'00000000-0000-0000-0000-000000000036',1,'CREATE','false',DEFAULT),
 (210,'forum_category',DEFAULT,'00000000-0000-0000-0000-000000000037',13,'CREATE','false',DEFAULT),
 (211,'forum_category',DEFAULT,'00000000-0000-0000-0000-000000000037',1,'CREATE','false',DEFAULT),
 (212,'room',DEFAULT,DEFAULT,17,'READ','true',DEFAULT),
 (213,'room',DEFAULT,DEFAULT,17,'CONTRIBUTE','true',DEFAULT),
 (214,'room',DEFAULT,DEFAULT,16,'READ','true',DEFAULT),
 (215,'room',DEFAULT,DEFAULT,16,'CREATE','true',DEFAULT),
 (216,'room',DEFAULT,DEFAULT,16,'CONTRIBUTE','true',DEFAULT),
 (217,'room',DEFAULT,DEFAULT,16,'UPDATE','true',DEFAULT),
 (218,'room',DEFAULT,DEFAULT,16,'DELETE','true',103),
 (219,'room',DEFAULT,DEFAULT,16,'GRANT','true',DEFAULT),
 (220,'virtual_contributor',DEFAULT,DEFAULT,1,'CREATE','true',DEFAULT),
 (221,'virtual_contributor',DEFAULT,DEFAULT,1,'READ','true',DEFAULT),
 (222,'virtual_contributor',DEFAULT,DEFAULT,1,'UPDATE','true',DEFAULT),
 (223,'virtual_contributor',DEFAULT,DEFAULT,1,'DELETE','true',DEFAULT),
 (224,'virtual_contributor',DEFAULT,DEFAULT,1,'PLATFORM_CONTENT_FULL_ACCESS','true',DEFAULT),
 (225,'virtual_contributor',DEFAULT,DEFAULT,2,'PLATFORM_OPERATIONS_ADMIN','false',DEFAULT),
 (226,'virtual_contributor',DEFAULT,DEFAULT,31,'CREATE','true',DEFAULT),
 (227,'virtual_contributor',DEFAULT,DEFAULT,31,'READ','true',DEFAULT),
 (228,'virtual_contributor',DEFAULT,DEFAULT,31,'UPDATE','true',DEFAULT),
 (229,'virtual_contributor',DEFAULT,DEFAULT,31,'DELETE','true',DEFAULT),
 (230,'virtual_contributor',DEFAULT,DEFAULT,31,'CONTRIBUTE','true',DEFAULT),
 (231,'virtual_contributor',DEFAULT,DEFAULT,31,'UPDATE_NAMEID','true',DEFAULT),
 (232,'virtual_contributor',DEFAULT,DEFAULT,14,'READ','true',27),
 (233,'virtual_contributor',DEFAULT,DEFAULT,29,'READ','true',28),
 (234,'virtual_contributor',DEFAULT,DEFAULT,14,'READ_META','false',DEFAULT),
 (235,'knowledge_base',DEFAULT,DEFAULT,1,'CREATE','true',DEFAULT),
 (236,'knowledge_base',DEFAULT,DEFAULT,1,'READ','true',DEFAULT),
 (237,'knowledge_base',DEFAULT,DEFAULT,1,'UPDATE','true',DEFAULT),
 (238,'knowledge_base',DEFAULT,DEFAULT,1,'DELETE','true',DEFAULT),
 (239,'knowledge_base',DEFAULT,DEFAULT,1,'PLATFORM_CONTENT_FULL_ACCESS','true',DEFAULT),
 (240,'knowledge_base',DEFAULT,DEFAULT,31,'CREATE','true',DEFAULT),
 (241,'knowledge_base',DEFAULT,DEFAULT,31,'READ','true',DEFAULT),
 (242,'knowledge_base',DEFAULT,DEFAULT,31,'UPDATE','true',DEFAULT),
 (243,'knowledge_base',DEFAULT,DEFAULT,31,'DELETE','true',DEFAULT),
 (244,'knowledge_base',DEFAULT,DEFAULT,31,'CONTRIBUTE','true',DEFAULT),
 (245,'knowledge_base',DEFAULT,DEFAULT,31,'UPDATE_NAMEID','true',DEFAULT),
 (246,'knowledge_base',DEFAULT,DEFAULT,14,'READ','true',29),
 (247,'knowledge_base',DEFAULT,DEFAULT,29,'READ','true',30),
 (248,'knowledge_base',DEFAULT,DEFAULT,14,'READ_META','false',33),
 (249,'knowledge_base',DEFAULT,DEFAULT,29,'READ_META','false',34),
 (250,'innovation_pack',DEFAULT,DEFAULT,31,'CREATE','true',DEFAULT),
 (251,'innovation_pack',DEFAULT,DEFAULT,31,'READ','true',DEFAULT),
 (252,'innovation_pack',DEFAULT,DEFAULT,31,'UPDATE','true',DEFAULT),
 (253,'innovation_pack',DEFAULT,DEFAULT,31,'DELETE','true',DEFAULT),
 (254,'innovation_pack',DEFAULT,DEFAULT,31,'GRANT','true',DEFAULT),
 (255,'innovation_hub',DEFAULT,DEFAULT,31,'CREATE','true',DEFAULT),
 (256,'innovation_hub',DEFAULT,DEFAULT,31,'READ','true',DEFAULT),
 (257,'innovation_hub',DEFAULT,DEFAULT,31,'UPDATE','true',DEFAULT),
 (258,'innovation_hub',DEFAULT,DEFAULT,31,'DELETE','true',DEFAULT),
 (259,'innovation_hub',DEFAULT,DEFAULT,31,'GRANT','true',DEFAULT),
 (260,'innovation_hub',DEFAULT,DEFAULT,14,'READ','true',DEFAULT),
 (261,'space',DEFAULT,DEFAULT,16,'INVITE','true',3),
 (262,'space',DEFAULT,DEFAULT,16,'ASSIGN_VC_FROM_ACCOUNT','false',3),
 (263,'space',DEFAULT,DEFAULT,16,'ASSIGN','false',62),
 (264,'space',DEFAULT,DEFAULT,25,'INVITE','true',3),
 (265,'space',DEFAULT,DEFAULT,25,'ASSIGN_VC_FROM_ACCOUNT','false',3),
 (266,'space',DEFAULT,DEFAULT,25,'ASSIGN','false',62),
 (267,'space',DEFAULT,DEFAULT,7,'INVITE','true',38),
 (268,'space',DEFAULT,DEFAULT,7,'ASSIGN_VC_FROM_ACCOUNT','false',38),
 (269,'space',DEFAULT,DEFAULT,7,'ASSIGN','false',39),
 (270,'space',DEFAULT,DEFAULT,21,'INVITE','true',63),
 (271,'space',DEFAULT,DEFAULT,21,'ASSIGN_VC_FROM_ACCOUNT','false',63),
 (272,'space',DEFAULT,DEFAULT,6,'READ','false',3),
 (273,'space',DEFAULT,DEFAULT,13,'APPLY','false',40),
 (274,'space',DEFAULT,DEFAULT,24,'APPLY','false',64),
 (275,'space',DEFAULT,DEFAULT,13,'APPLY','false',41),
 (276,'space',DEFAULT,DEFAULT,28,'APPLY','false',65),
 (277,'space',DEFAULT,DEFAULT,13,'JOIN','false',42),
 (278,'space',DEFAULT,DEFAULT,24,'JOIN','false',66),
 (279,'space',DEFAULT,DEFAULT,13,'JOIN','false',43),
 (280,'space',DEFAULT,DEFAULT,28,'JOIN','false',67),
 (281,'space',DEFAULT,DEFAULT,35,'JOIN','false',44),
 (282,'organization',DEFAULT,DEFAULT,16,'ASSIGN','false',DEFAULT),
 (283,'organization',DEFAULT,DEFAULT,18,'ASSIGN','false',DEFAULT),
 (284,'organization',DEFAULT,DEFAULT,13,'APPLY','false',DEFAULT),
 (285,'organization',DEFAULT,DEFAULT,7,'PLATFORM_SUPPORT_ORG_MEMBERSHIP','true',DEFAULT),
 (286,'organization',DEFAULT,DEFAULT,7,'INVITE','false',DEFAULT),
 (287,'membership_request','membership_application',DEFAULT,34,'READ','true',3),
 (288,'membership_request','membership_application',DEFAULT,34,'UPDATE','true',3),
 (289,'membership_request','membership_application',DEFAULT,34,'DELETE','true',3),
 (290,'membership_request','membership_invitation',DEFAULT,33,'READ','true',3),
 (291,'membership_request','membership_invitation',DEFAULT,33,'UPDATE','true',3),
 (292,'membership_request','membership_invitation',DEFAULT,33,'ROLESET_ENTRY_ROLE_INVITE_ACCEPT','true',3),
 (293,'post',DEFAULT,DEFAULT,38,'CREATE','true',45),
 (294,'post',DEFAULT,DEFAULT,38,'READ','true',45),
 (295,'post',DEFAULT,DEFAULT,38,'UPDATE','true',45),
 (296,'post',DEFAULT,DEFAULT,38,'DELETE','true',45),
 (297,'post',DEFAULT,DEFAULT,1,'UPDATE_CALLOUT_PUBLISHER','false',99),
 (298,'post',DEFAULT,DEFAULT,6,'UPDATE_CALLOUT_PUBLISHER','false',99),
 (299,'post',DEFAULT,DEFAULT,23,'READ','true',68),
 (300,'post',DEFAULT,DEFAULT,25,'READ','true',68),
 (301,'post',DEFAULT,DEFAULT,38,'READ','true',47),
 (302,'post',DEFAULT,DEFAULT,7,'READ','true',69),
 (303,'post',DEFAULT,DEFAULT,38,'CREATE','true',98),
 (304,'post',DEFAULT,DEFAULT,38,'READ','true',73),
 (305,'post',DEFAULT,DEFAULT,38,'UPDATE','true',98),
 (306,'post',DEFAULT,DEFAULT,38,'DELETE','false',98),
 (307,'post',DEFAULT,DEFAULT,6,'MOVE','false',98),
 (308,'post',DEFAULT,DEFAULT,7,'MOVE','false',49),
 (309,'post',DEFAULT,DEFAULT,6,'MOVE_POST','false',98),
 (310,'post',DEFAULT,DEFAULT,7,'MOVE_POST','false',49),
 (311,'post','link',DEFAULT,38,'DELETE','false',50),
 (312,'space',DEFAULT,DEFAULT,16,'MOVE','true',3),
 (313,'space',DEFAULT,DEFAULT,25,'MOVE','true',3),
 (314,'space',DEFAULT,DEFAULT,16,'MOVE_POST','true',3),
 (315,'space',DEFAULT,DEFAULT,25,'MOVE_POST','true',3),
 (316,'space',DEFAULT,DEFAULT,16,'PUBLIC_SHARE','true',70),
 (317,'space',DEFAULT,DEFAULT,25,'PUBLIC_SHARE','true',70),
 (318,'post','gallery',DEFAULT,38,'UPDATE','false',99),
 (319,'post','gallery',DEFAULT,38,'DELETE','false',99),
 (320,'post','event',DEFAULT,38,'CREATE','false',96),
 (321,'post','event',DEFAULT,38,'READ','false',96),
 (322,'post','event',DEFAULT,38,'UPDATE','false',96),
 (323,'post','event',DEFAULT,38,'DELETE','false',96),
 (324,'document',DEFAULT,DEFAULT,38,'UPDATE_CONTENT','true',96),
 (325,'document',DEFAULT,DEFAULT,38,'CONTRIBUTE','true',96),
 (326,'document',DEFAULT,DEFAULT,38,'DELETE','true',96),
 (327,'document',DEFAULT,DEFAULT,38,'PUBLIC_SHARE','true',84),
 (328,'document',DEFAULT,DEFAULT,22,'READ','true',70),
 (329,'document',DEFAULT,DEFAULT,22,'UPDATE_CONTENT','true',70),
 (330,'document',DEFAULT,DEFAULT,22,'CONTRIBUTE','true',70),
 (331,'platform',DEFAULT,DEFAULT,6,'PLATFORM_SECTION_TRANSFER','false',DEFAULT),
 (332,'space',DEFAULT,DEFAULT,13,'READ','true',59),
 (333,'organization',DEFAULT,DEFAULT,14,'READ','false',DEFAULT),
 (334,'organization',DEFAULT,DEFAULT,13,'READ_ORGANIZATION_DETAILS','false',DEFAULT),
 (335,'user',DEFAULT,DEFAULT,18,'PARK_ACTOR_SCRUB','false',DEFAULT),
 (337,'guest',DEFAULT,DEFAULT,41,'PARK_ACTOR_SCRUB','false',DEFAULT),
 (338,'user',DEFAULT,DEFAULT,3,'PARK_ACTOR_SCRUB','false',DEFAULT),
 (340,'guest',DEFAULT,DEFAULT,3,'PARK_ACTOR_SCRUB','false',DEFAULT),
 (341,'room',DEFAULT,DEFAULT,7,'DELETE_MESSAGE','false',60),
 (342,'post','form_response',DEFAULT,52,'READ','true',71),
 (343,'post','form_response',DEFAULT,43,'READ','true',72),
 (344,'user',DEFAULT,DEFAULT,13,'CREATE_MESSAGE','false',85),
 (345,'organization',DEFAULT,DEFAULT,13,'CREATE_MESSAGE','false',85),
 (346,'organization',DEFAULT,DEFAULT,44,'CREATE_MESSAGE','false',86),
 (347,'organization',DEFAULT,DEFAULT,45,'CREATE_MESSAGE','false',86),
 (348,'organization',DEFAULT,DEFAULT,36,'CREATE_MESSAGE','false',86),
 (349,'organization',DEFAULT,DEFAULT,46,'CREATE_MESSAGE','false',86),
 (350,'organization',DEFAULT,DEFAULT,47,'CREATE_MESSAGE','false',86),
 (351,'organization',DEFAULT,DEFAULT,48,'CREATE_MESSAGE','false',86),
 (352,'organization',DEFAULT,DEFAULT,49,'CREATE_MESSAGE','false',86),
 (353,'organization',DEFAULT,DEFAULT,50,'CREATE_MESSAGE','false',86),
 (354,'organization',DEFAULT,DEFAULT,51,'CREATE_MESSAGE','false',86),
 (355,'space',DEFAULT,DEFAULT,17,'SELF_LEAVE','false',DEFAULT),
 (356,'organization',DEFAULT,DEFAULT,19,'SELF_LEAVE','false',DEFAULT),
 (357,'virtual_contributor',DEFAULT,DEFAULT,13,'CREATE_MESSAGE','false',85),
 (358,'account',DEFAULT,DEFAULT,4,'READ_LICENSE','false',DEFAULT),
 (359,'account',DEFAULT,DEFAULT,16,'READ_LICENSE','false',DEFAULT),
 (360,'post','form_response',DEFAULT,38,'DELETE','false',89),
 (361,'post','task',DEFAULT,38,'READ','true',97),
 (362,'post','task',DEFAULT,38,'UPDATE','true',97),
 (363,'post','task',DEFAULT,38,'DELETE','false',97),
 (364,'post','form_response',DEFAULT,7,'READ','true',88),
 (365,'platform',DEFAULT,DEFAULT,6,'TRANSFER_RESOURCE_OFFER','false',DEFAULT),
 (366,'platform',DEFAULT,DEFAULT,6,'TRANSFER_RESOURCE_ACCEPT','false',DEFAULT),
 (367,'document',DEFAULT,DEFAULT,38,'UPDATE','false',96),
 (368,'post','form',DEFAULT,52,'READ_RESPONSES','false',90),
 (369,'post','form',DEFAULT,43,'READ_RESPONSES','false',91),
 (370,'post','form',DEFAULT,7,'READ_RESPONSES','false',92),
 (371,'user',DEFAULT,DEFAULT,41,'READ_USER_AUTHENTICATION','false',DEFAULT),
 (372,'membership_request','membership_invitation',DEFAULT,33,'READ','true',1),
 (373,'membership_request','membership_application',DEFAULT,34,'READ','true',1),
 (376,'virtual_contributor',DEFAULT,DEFAULT,31,'GRANT','false',DEFAULT),
 (377,'user',DEFAULT,DEFAULT,13,'SEND_CONTACT_MESSAGE','false',95),
 (378,'guest',DEFAULT,DEFAULT,41,'READ_META','false',DEFAULT),
 (379,'platform',DEFAULT,DEFAULT,1,'PLATFORM_PROMOTE_MANAGE','false',DEFAULT),
 (380,'platform',DEFAULT,DEFAULT,4,'PLATFORM_PROMOTE_MANAGE','false',DEFAULT),
 (381,'platform',DEFAULT,DEFAULT,7,'PLATFORM_SECOND_FACTOR_RESET','false',DEFAULT),
 (382,'platform',DEFAULT,DEFAULT,3,'PLATFORM_SECOND_FACTOR_RESET','false',DEFAULT),
 (383,'membership_request','membership_invitation',DEFAULT,33,'UPDATE','true',1),
 (384,'membership_request','membership_invitation',DEFAULT,33,'ROLESET_ENTRY_ROLE_INVITE_ACCEPT','true',1),
 (385,'user',DEFAULT,DEFAULT,4,'READ_ACTOR_ACCOUNT','false',DEFAULT),
 (386,'organization',DEFAULT,DEFAULT,4,'READ_ACTOR_ACCOUNT','false',DEFAULT),
 (387,'service_actor','assistant',DEFAULT,2,'ACTOR_API_KEY_MINT','false',DEFAULT),
 (388,'user',DEFAULT,DEFAULT,6,'READ_ACTOR_ACCOUNT','false',DEFAULT),
 (389,'user',DEFAULT,DEFAULT,31,'READ_ACTOR_ACCOUNT','false',DEFAULT),
 (390,'organization',DEFAULT,DEFAULT,6,'READ_ACTOR_ACCOUNT','false',DEFAULT),
 (391,'organization',DEFAULT,DEFAULT,31,'READ_ACTOR_ACCOUNT','false',DEFAULT),
 (392,'space',DEFAULT,DEFAULT,16,'SELF_LEAVE','false',DEFAULT),
 (393,'space',DEFAULT,DEFAULT,54,'SELF_LEAVE','false',DEFAULT),
 (394,'organization',DEFAULT,DEFAULT,16,'SELF_LEAVE','false',DEFAULT),
 (395,'organization',DEFAULT,DEFAULT,18,'SELF_LEAVE','false',DEFAULT),
 (396,'account',DEFAULT,DEFAULT,16,'SELF_LEAVE','false',DEFAULT),
 (397,'account',DEFAULT,DEFAULT,18,'SELF_LEAVE','false',DEFAULT),
 (398,'platform',DEFAULT,DEFAULT,9,'SELF_LEAVE','false',DEFAULT),
 (399,'platform',DEFAULT,DEFAULT,1,'SELF_LEAVE','false',DEFAULT),
 (400,'platform',DEFAULT,DEFAULT,55,'SELF_LEAVE','false',DEFAULT),
 (401,'platform',DEFAULT,DEFAULT,11,'SELF_LEAVE','false',DEFAULT),
 (402,'platform',DEFAULT,DEFAULT,56,'SELF_LEAVE','false',DEFAULT),
 (403,'platform',DEFAULT,DEFAULT,12,'SELF_LEAVE','false',DEFAULT),
 (404,'platform',DEFAULT,DEFAULT,4,'SELF_LEAVE','false',DEFAULT),
 (405,'platform',DEFAULT,DEFAULT,2,'SELF_LEAVE','false',DEFAULT),
 (406,'platform',DEFAULT,DEFAULT,6,'SELF_LEAVE','false',DEFAULT),
 (407,'platform',DEFAULT,DEFAULT,10,'SELF_LEAVE','false',DEFAULT),
 (408,'platform',DEFAULT,DEFAULT,8,'SELF_LEAVE','false',DEFAULT),
 (409,'platform',DEFAULT,DEFAULT,5,'SELF_LEAVE','false',DEFAULT),
 (410,'platform',DEFAULT,DEFAULT,7,'SELF_LEAVE','false',DEFAULT),
 (411,'platform',DEFAULT,DEFAULT,3,'SELF_LEAVE','false',DEFAULT),
 (412,'membership_request','membership_application',DEFAULT,34,'UPDATE','true',1),
 (413,'membership_request','membership_application',DEFAULT,34,'DELETE','true',1),
 (414,'space',DEFAULT,DEFAULT,6,'UPDATE_NAMEID','false',3);

-- inheritance: rules/inheritance.tsv (24 rows)
INSERT INTO public.inheritance (id,target_type,target_kind,target_id,edge,excluded,condition) VALUES
 (1,'ai_persona',DEFAULT,DEFAULT,'auth_source','{}',DEFAULT),
 (2,'licensing',DEFAULT,DEFAULT,'auth_source','{CREATE,UPDATE,DELETE}',DEFAULT),
 (3,'messaging',DEFAULT,DEFAULT,'auth_source','{}',DEFAULT),
 (4,'forum',DEFAULT,DEFAULT,'auth_source','{}',DEFAULT),
 (5,'post',DEFAULT,DEFAULT,'forum','{UPDATE,DELETE}',25),
 (6,'room',DEFAULT,DEFAULT,'forum','{GRANT}',DEFAULT),
 (7,'forum_category',DEFAULT,DEFAULT,'auth_source','{ACCESS_INTERACTIVE_GUIDANCE,ACCESS_VIRTUAL_ASSISTANT,ACCOUNT_LICENSE_MANAGE,ACTOR_API_KEY_MINT,APPLY,ASSIGN,ASSIGN_VC_FROM_ACCOUNT,CONTRIBUTE,CREATE,CREATE_CALLOUT,CREATE_INNOVATION_HUB,CREATE_INNOVATION_PACK,CREATE_MESSAGE,CREATE_MESSAGE_REACTION,CREATE_MESSAGE_REPLY,CREATE_ORGANIZATION,CREATE_SPACE,CREATE_SUBSPACE,CREATE_VIRTUAL,DELETE,DELETE_MESSAGE,DELETE_ORGANIZATION,FEATURE_ROLE_ASSIGN,FEATURE_ROLE_HOLDERS_READ,FILE_DELETE,FILE_UPLOAD,GRANT,INVITE,JOIN,MOVE,MOVE_POST,MOVE_TASK,PARK_ACTOR_SCRUB,PLATFORM_AUDIT_READ,PLATFORM_CONTENT_FULL_ACCESS,PLATFORM_FORUM_MANAGE,PLATFORM_LICENSING_LISTS_READ,PLATFORM_LIST_INNOVATION_HUBS,PLATFORM_LIST_INNOVATION_PACKS,PLATFORM_LIST_ORGANIZATIONS,PLATFORM_LIST_SPACES,PLATFORM_LIST_USERS,PLATFORM_LIST_VIRTUAL_CONTRIBUTORS,PLATFORM_OPERATIONS_ADMIN,PLATFORM_PROMOTE_MANAGE,PLATFORM_ROLES_ASSIGN,PLATFORM_ROLE_HOLDERS_READ,PLATFORM_SECOND_FACTOR_RESET,PLATFORM_SECTION_AUTHORIZATION,PLATFORM_SECTION_AUTHORIZATION_POLICIES,PLATFORM_SECTION_ORGANIZATIONS,PLATFORM_SECTION_SPACES,PLATFORM_SECTION_TRANSFER,PLATFORM_SECTION_USERS,PLATFORM_SETTINGS_ADMIN,PLATFORM_SUPPORT_LISTS_READ,PLATFORM_SUPPORT_ORG_MEMBERSHIP,PLATFORM_SUPPORT_ORG_RESOURCES,PLATFORM_USERS_ADMIN,PUBLIC_SHARE,READ_ACTOR_ACCOUNT,READ_LICENSE,READ_META,READ_ORGANIZATION_DETAILS,READ_RESPONSES,READ_USERS,READ_USER_AUTHENTICATION,READ_USER_PII,READ_USER_SETTINGS,REQUEST_ORGANIZATION_VERIFICATION,ROLESET_ENTRY_ROLE_ASSIGN_ORGANIZATION,ROLESET_ENTRY_ROLE_INVITE_ACCEPT,SELF_ACCEPT,SELF_DECLINE,SELF_LEAVE,SELF_WITHDRAW,SEND_CONTACT_MESSAGE,SET_SERVICE_PROFILE,TRANSFER_RESOURCE_ACCEPT,TRANSFER_RESOURCE_OFFER,UPDATE,UPDATE_CALLOUT_PUBLISHER,UPDATE_CONTENT,UPDATE_INNOVATION_FLOW,UPDATE_NAMEID,VERIFY_ORGANIZATION}',DEFAULT),
 (8,'membership_request','membership_offer',DEFAULT,'auth_source','{INVITE}',DEFAULT),
 (9,'innovation_pack',DEFAULT,DEFAULT,'auth_source','{}',DEFAULT),
 (10,'innovation_hub',DEFAULT,DEFAULT,'auth_source','{}',DEFAULT),
 (11,'template',DEFAULT,DEFAULT,'auth_source','{PUBLIC_SHARE,INVITE}',DEFAULT),
 (12,'space',DEFAULT,DEFAULT,'auth_source','{}',35),
 (13,'space',DEFAULT,DEFAULT,'auth_source','{MOVE,MOVE_POST,PUBLIC_SHARE,INVITE}',36),
 (14,'room',DEFAULT,DEFAULT,'auth_source','{GRANT,INVITE}',2),
 (15,'membership_request','membership_application',DEFAULT,'auth_source','{READ,INVITE}',DEFAULT),
 (16,'membership_request','membership_invitation',DEFAULT,'auth_source','{READ}',DEFAULT),
 (17,'membership_request','platform_invitation',DEFAULT,'auth_source','{READ}',DEFAULT),
 (18,'post',DEFAULT,DEFAULT,'auth_source','{INVITE}',52),
 (19,'post',DEFAULT,DEFAULT,'auth_source','{READ,INVITE}',47),
 (20,'post',DEFAULT,DEFAULT,'auth_source','{INVITE}',53),
 (21,'post',DEFAULT,DEFAULT,'auth_source','{}',48),
 (22,'post','event',DEFAULT,'auth_source','{INVITE}',DEFAULT),
 (23,'document',DEFAULT,DEFAULT,'auth_source','{INVITE}',DEFAULT),
 (24,'post','task',DEFAULT,'auth_source','{}',87);

-- implication: rules/implication.tsv (153 rows)
INSERT INTO public.implication (id,target_type,target_kind,target_id,source,output,condition) VALUES
 (1,'user',DEFAULT,DEFAULT,'UPDATE','READ_USER_SETTINGS',DEFAULT),
 (2,'virtual_contributor',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (3,'knowledge_base',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (4,'space',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (5,'space',DEFAULT,DEFAULT,'READ','READ_LICENSE',DEFAULT),
 (6,'space',DEFAULT,DEFAULT,'CREATE','CREATE_SUBSPACE',DEFAULT),
 (7,'space',DEFAULT,DEFAULT,'CREATE','UPDATE_INNOVATION_FLOW',DEFAULT),
 (8,'space',DEFAULT,DEFAULT,'CREATE','CREATE_CALLOUT',DEFAULT),
 (9,'knowledge_base',DEFAULT,DEFAULT,'CREATE','CREATE_CALLOUT',DEFAULT),
 (10,'space',DEFAULT,DEFAULT,'CONTRIBUTE','CREATE_CALLOUT',37),
 (11,'knowledge_base',DEFAULT,DEFAULT,'CONTRIBUTE','CREATE_CALLOUT',37),
 (12,'platform',DEFAULT,DEFAULT,'ASSIGN','INVITE',DEFAULT),
 (13,'space',DEFAULT,DEFAULT,'ASSIGN','INVITE',DEFAULT),
 (14,'organization',DEFAULT,DEFAULT,'ASSIGN','INVITE',DEFAULT),
 (15,'space',DEFAULT,DEFAULT,'GRANT','ASSIGN_VC_FROM_ACCOUNT',DEFAULT),
 (16,'post',DEFAULT,DEFAULT,'CREATE','CONTRIBUTE',46),
 (17,'post',DEFAULT,DEFAULT,'CONTRIBUTE','MOVE_TASK',54),
 (18,'post',DEFAULT,DEFAULT,'UPDATE','MOVE_TASK',54),
 (19,'document',DEFAULT,DEFAULT,'UPDATE','UPDATE_CONTENT',55),
 (20,'document',DEFAULT,DEFAULT,'CONTRIBUTE','UPDATE_CONTENT',56),
 (21,'document',DEFAULT,DEFAULT,'GRANT','PUBLIC_SHARE',51),
 (22,'innovation_hub',DEFAULT,DEFAULT,'PLATFORM_SUPPORT_ORG_RESOURCES','UPDATE',DEFAULT),
 (23,'innovation_pack',DEFAULT,DEFAULT,'PLATFORM_SUPPORT_ORG_RESOURCES','UPDATE',DEFAULT),
 (24,'template',DEFAULT,DEFAULT,'PLATFORM_SUPPORT_ORG_RESOURCES','UPDATE',DEFAULT),
 (25,'innovation_hub',DEFAULT,DEFAULT,'PLATFORM_SUPPORT_ORG_RESOURCES','CREATE',DEFAULT),
 (26,'innovation_pack',DEFAULT,DEFAULT,'PLATFORM_SUPPORT_ORG_RESOURCES','CREATE',DEFAULT),
 (27,'template',DEFAULT,DEFAULT,'PLATFORM_SUPPORT_ORG_RESOURCES','CREATE',DEFAULT),
 (28,'innovation_hub',DEFAULT,DEFAULT,'PLATFORM_SUPPORT_ORG_RESOURCES','FILE_UPLOAD',DEFAULT),
 (29,'innovation_pack',DEFAULT,DEFAULT,'PLATFORM_SUPPORT_ORG_RESOURCES','FILE_UPLOAD',DEFAULT),
 (30,'template',DEFAULT,DEFAULT,'PLATFORM_SUPPORT_ORG_RESOURCES','FILE_UPLOAD',DEFAULT),
 (31,'template',DEFAULT,DEFAULT,'PLATFORM_SUPPORT_ORG_RESOURCES','DELETE',DEFAULT),
 (32,'innovation_pack',DEFAULT,DEFAULT,'PLATFORM_CONTENT_FULL_ACCESS','DELETE',DEFAULT),
 (33,'innovation_hub',DEFAULT,DEFAULT,'PLATFORM_CONTENT_FULL_ACCESS','DELETE',DEFAULT),
 (34,'platform',DEFAULT,DEFAULT,'PLATFORM_CONTENT_FULL_ACCESS','PLATFORM_LIST_SPACES',DEFAULT),
 (35,'platform',DEFAULT,DEFAULT,'PLATFORM_LICENSING_LISTS_READ','PLATFORM_LIST_SPACES',DEFAULT),
 (36,'platform',DEFAULT,DEFAULT,'PLATFORM_USERS_ADMIN','PLATFORM_LIST_USERS',DEFAULT),
 (37,'platform',DEFAULT,DEFAULT,'PLATFORM_LICENSING_LISTS_READ','PLATFORM_LIST_USERS',DEFAULT),
 (38,'platform',DEFAULT,DEFAULT,'PLATFORM_CONTENT_FULL_ACCESS','PLATFORM_LIST_ORGANIZATIONS',DEFAULT),
 (39,'platform',DEFAULT,DEFAULT,'PLATFORM_SUPPORT_LISTS_READ','PLATFORM_LIST_ORGANIZATIONS',DEFAULT),
 (40,'platform',DEFAULT,DEFAULT,'PLATFORM_LICENSING_LISTS_READ','PLATFORM_LIST_ORGANIZATIONS',DEFAULT),
 (41,'platform',DEFAULT,DEFAULT,'PLATFORM_CONTENT_FULL_ACCESS','PLATFORM_LIST_INNOVATION_HUBS',DEFAULT),
 (42,'platform',DEFAULT,DEFAULT,'PLATFORM_SUPPORT_LISTS_READ','PLATFORM_LIST_INNOVATION_HUBS',DEFAULT),
 (43,'platform',DEFAULT,DEFAULT,'PLATFORM_CONTENT_FULL_ACCESS','PLATFORM_LIST_INNOVATION_PACKS',DEFAULT),
 (44,'platform',DEFAULT,DEFAULT,'PLATFORM_SUPPORT_LISTS_READ','PLATFORM_LIST_INNOVATION_PACKS',DEFAULT),
 (45,'platform',DEFAULT,DEFAULT,'PLATFORM_CONTENT_FULL_ACCESS','PLATFORM_LIST_VIRTUAL_CONTRIBUTORS',DEFAULT),
 (46,'platform',DEFAULT,DEFAULT,'PLATFORM_ROLE_HOLDERS_READ','FEATURE_ROLE_HOLDERS_READ',DEFAULT),
 (47,'platform',DEFAULT,DEFAULT,'PLATFORM_CONTENT_FULL_ACCESS','PLATFORM_SECTION_SPACES',DEFAULT),
 (48,'platform',DEFAULT,DEFAULT,'PLATFORM_USERS_ADMIN','PLATFORM_SECTION_USERS',DEFAULT),
 (49,'platform',DEFAULT,DEFAULT,'PLATFORM_CONTENT_FULL_ACCESS','PLATFORM_SECTION_ORGANIZATIONS',DEFAULT),
 (50,'platform',DEFAULT,DEFAULT,'PLATFORM_SUPPORT_LISTS_READ','PLATFORM_SECTION_ORGANIZATIONS',DEFAULT),
 (51,'platform',DEFAULT,DEFAULT,'PLATFORM_ROLES_ASSIGN','PLATFORM_SECTION_AUTHORIZATION',DEFAULT),
 (52,'platform',DEFAULT,DEFAULT,'FEATURE_ROLE_ASSIGN','PLATFORM_SECTION_AUTHORIZATION',DEFAULT),
 (53,'platform',DEFAULT,DEFAULT,'PLATFORM_ROLE_HOLDERS_READ','PLATFORM_SECTION_AUTHORIZATION',DEFAULT),
 (54,'platform',DEFAULT,DEFAULT,'FEATURE_ROLE_HOLDERS_READ','PLATFORM_SECTION_AUTHORIZATION',DEFAULT),
 (55,'platform',DEFAULT,DEFAULT,'PLATFORM_OPERATIONS_ADMIN','PLATFORM_SECTION_AUTHORIZATION_POLICIES',DEFAULT),
 (56,'post',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (57,'user',DEFAULT,DEFAULT,'UPDATE','FILE_UPLOAD',DEFAULT),
 (58,'account',DEFAULT,DEFAULT,'UPDATE','FILE_UPLOAD',DEFAULT),
 (59,'organization',DEFAULT,DEFAULT,'UPDATE','FILE_UPLOAD',DEFAULT),
 (60,'virtual_contributor',DEFAULT,DEFAULT,'UPDATE','FILE_UPLOAD',DEFAULT),
 (61,'space',DEFAULT,DEFAULT,'UPDATE','FILE_UPLOAD',DEFAULT),
 (62,'knowledge_base',DEFAULT,DEFAULT,'UPDATE','FILE_UPLOAD',DEFAULT),
 (63,'post',DEFAULT,DEFAULT,'UPDATE','FILE_UPLOAD',DEFAULT),
 (64,'template',DEFAULT,DEFAULT,'UPDATE','FILE_UPLOAD',DEFAULT),
 (65,'document',DEFAULT,DEFAULT,'UPDATE','FILE_UPLOAD',DEFAULT),
 (66,'innovation_pack',DEFAULT,DEFAULT,'UPDATE','FILE_UPLOAD',DEFAULT),
 (67,'innovation_hub',DEFAULT,DEFAULT,'UPDATE','FILE_UPLOAD',DEFAULT),
 (68,'platform',DEFAULT,DEFAULT,'UPDATE','FILE_UPLOAD',DEFAULT),
 (69,'room',DEFAULT,DEFAULT,'UPDATE','FILE_UPLOAD',DEFAULT),
 (70,'user',DEFAULT,DEFAULT,'CONTRIBUTE','FILE_UPLOAD',DEFAULT),
 (71,'account',DEFAULT,DEFAULT,'CONTRIBUTE','FILE_UPLOAD',DEFAULT),
 (72,'organization',DEFAULT,DEFAULT,'CONTRIBUTE','FILE_UPLOAD',DEFAULT),
 (73,'virtual_contributor',DEFAULT,DEFAULT,'CONTRIBUTE','FILE_UPLOAD',DEFAULT),
 (74,'space',DEFAULT,DEFAULT,'CONTRIBUTE','FILE_UPLOAD',DEFAULT),
 (75,'knowledge_base',DEFAULT,DEFAULT,'CONTRIBUTE','FILE_UPLOAD',DEFAULT),
 (76,'post',DEFAULT,DEFAULT,'CONTRIBUTE','FILE_UPLOAD',DEFAULT),
 (77,'template',DEFAULT,DEFAULT,'CONTRIBUTE','FILE_UPLOAD',DEFAULT),
 (78,'document',DEFAULT,DEFAULT,'CONTRIBUTE','FILE_UPLOAD',DEFAULT),
 (79,'innovation_pack',DEFAULT,DEFAULT,'CONTRIBUTE','FILE_UPLOAD',DEFAULT),
 (80,'innovation_hub',DEFAULT,DEFAULT,'CONTRIBUTE','FILE_UPLOAD',DEFAULT),
 (81,'platform',DEFAULT,DEFAULT,'CONTRIBUTE','FILE_UPLOAD',DEFAULT),
 (82,'room',DEFAULT,DEFAULT,'CONTRIBUTE','FILE_UPLOAD',DEFAULT),
 (83,'user',DEFAULT,DEFAULT,'DELETE','FILE_DELETE',DEFAULT),
 (84,'account',DEFAULT,DEFAULT,'DELETE','FILE_DELETE',DEFAULT),
 (85,'organization',DEFAULT,DEFAULT,'DELETE','FILE_DELETE',DEFAULT),
 (86,'virtual_contributor',DEFAULT,DEFAULT,'DELETE','FILE_DELETE',DEFAULT),
 (87,'space',DEFAULT,DEFAULT,'DELETE','FILE_DELETE',DEFAULT),
 (88,'knowledge_base',DEFAULT,DEFAULT,'DELETE','FILE_DELETE',DEFAULT),
 (89,'post',DEFAULT,DEFAULT,'DELETE','FILE_DELETE',DEFAULT),
 (90,'template',DEFAULT,DEFAULT,'DELETE','FILE_DELETE',DEFAULT),
 (91,'document',DEFAULT,DEFAULT,'DELETE','FILE_DELETE',DEFAULT),
 (92,'innovation_pack',DEFAULT,DEFAULT,'DELETE','FILE_DELETE',DEFAULT),
 (93,'innovation_hub',DEFAULT,DEFAULT,'DELETE','FILE_DELETE',DEFAULT),
 (94,'platform',DEFAULT,DEFAULT,'DELETE','FILE_DELETE',DEFAULT),
 (95,'room',DEFAULT,DEFAULT,'DELETE','FILE_DELETE',DEFAULT),
 (96,'room',DEFAULT,DEFAULT,'CREATE','CREATE_MESSAGE',57),
 (97,'room',DEFAULT,DEFAULT,'CREATE','CREATE_MESSAGE',58),
 (98,'room',DEFAULT,DEFAULT,'CREATE','CREATE_MESSAGE_REPLY',57),
 (99,'room',DEFAULT,DEFAULT,'CREATE','CREATE_MESSAGE_REPLY',58),
 (100,'room',DEFAULT,DEFAULT,'CREATE','CREATE_MESSAGE_REACTION',DEFAULT),
 (101,'room',DEFAULT,DEFAULT,'CONTRIBUTE','CREATE_MESSAGE',57),
 (102,'room',DEFAULT,DEFAULT,'CONTRIBUTE','CREATE_MESSAGE',58),
 (103,'room',DEFAULT,DEFAULT,'CONTRIBUTE','CREATE_MESSAGE_REPLY',57),
 (104,'room',DEFAULT,DEFAULT,'CONTRIBUTE','CREATE_MESSAGE_REPLY',58),
 (105,'room',DEFAULT,DEFAULT,'CONTRIBUTE','CREATE_MESSAGE_REACTION',DEFAULT),
 (106,'room',DEFAULT,DEFAULT,'DELETE','DELETE_MESSAGE',DEFAULT),
 (107,'account',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (108,'ai_persona',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (109,'ai_server',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (110,'anonymous',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (111,'document',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (112,'forum',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (113,'forum_category',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (114,'guest',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (115,'innovation_hub',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (116,'innovation_pack',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (117,'licensing',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (118,'membership_request',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (119,'messaging',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (120,'organization',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (121,'parked_actor',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (122,'platform',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (123,'room',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (124,'service_actor',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (125,'template',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (126,'user',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (127,'tombstone',DEFAULT,DEFAULT,'READ','READ_META',DEFAULT),
 (128,'user',DEFAULT,DEFAULT,'PLATFORM_USERS_ADMIN','READ_USER_AUTHENTICATION',DEFAULT),
 (129,'membership_request',DEFAULT,DEFAULT,'GRANT','READ',DEFAULT),
 (130,'membership_request',DEFAULT,DEFAULT,'UPDATE','READ',101),
 (131,'membership_request',DEFAULT,DEFAULT,'PLATFORM_SUPPORT_ORG_MEMBERSHIP','READ',DEFAULT),
 (132,'membership_request',DEFAULT,DEFAULT,'GRANT','READ_META',DEFAULT),
 (133,'membership_request',DEFAULT,DEFAULT,'UPDATE','READ_META',101),
 (134,'membership_request',DEFAULT,DEFAULT,'PLATFORM_SUPPORT_ORG_MEMBERSHIP','READ_META',DEFAULT),
 (135,'platform',DEFAULT,DEFAULT,'PLATFORM_ROLE_HOLDERS_READ','READ',DEFAULT),
 (136,'platform',DEFAULT,DEFAULT,'FEATURE_ROLE_HOLDERS_READ','READ',DEFAULT),
 (137,'platform',DEFAULT,DEFAULT,'PLATFORM_ROLE_HOLDERS_READ','READ_META',DEFAULT),
 (138,'platform',DEFAULT,DEFAULT,'FEATURE_ROLE_HOLDERS_READ','READ_META',DEFAULT),
 (139,'post',DEFAULT,DEFAULT,'PLATFORM_FORUM_MANAGE','UPDATE',25),
 (140,'post',DEFAULT,DEFAULT,'PLATFORM_FORUM_MANAGE','DELETE',25),
 (141,'post',DEFAULT,DEFAULT,'PLATFORM_FORUM_MANAGE','MOVE',25),
 (142,'document',DEFAULT,DEFAULT,'UPDATE','UPDATE_CONTENT',56),
 (143,'user',DEFAULT,DEFAULT,'READ_USER_PII','READ_ACTOR_ACCOUNT',DEFAULT),
 (144,'organization',DEFAULT,DEFAULT,'UPDATE','READ_ACTOR_ACCOUNT',DEFAULT),
 (145,'membership_request','platform_invitation',DEFAULT,'PLATFORM_SUPPORT_ORG_MEMBERSHIP','DELETE',100),
 (146,'organization',DEFAULT,DEFAULT,'GRANT','PLATFORM_SUPPORT_ORG_MEMBERSHIP',DEFAULT),
 (147,'membership_request','membership_application',DEFAULT,'PLATFORM_SUPPORT_ORG_MEMBERSHIP','GRANT',1),
 (148,'membership_request','membership_application',DEFAULT,'PLATFORM_SUPPORT_ORG_MEMBERSHIP','UPDATE',1),
 (149,'membership_request','membership_invitation',DEFAULT,'PLATFORM_SUPPORT_ORG_MEMBERSHIP','DELETE',1),
 (150,'organization',DEFAULT,DEFAULT,'DELETE','PARK_ACTOR_SCRUB',DEFAULT),
 (151,'organization',DEFAULT,DEFAULT,'DELETE_ORGANIZATION','PARK_ACTOR_SCRUB',DEFAULT),
 (152,'membership_request',DEFAULT,DEFAULT,'INVITE','READ',DEFAULT),
 (153,'membership_request',DEFAULT,DEFAULT,'INVITE','READ_META',DEFAULT);

-- eligibility_rule: rules/eligibility_rule.tsv (0 rows)

-- authz_path_step: rules/authz_path_step.tsv (39 rows)
INSERT INTO public.authz_path_step (relation,variant,ordinal,kind,direction,pick,repeat,include_origin,reference_role,credential_role,candidate_type,parent_type,origin_condition,while_condition) VALUES
 ('auth_source','1','1','parent','forward','each','false','false',NULL,NULL,NULL,NULL,NULL,NULL),
 ('creator','1','1','creator','forward','each','false','false',NULL,NULL,NULL,NULL,NULL,NULL),
 ('root','1','1','parent','forward','nearest','true','true',NULL,NULL,'space','platform',NULL,NULL),
 ('ancestors','1','1','parent','forward','each','true','false',NULL,NULL,NULL,NULL,NULL,NULL),
 ('parent_spaces','1','1','parent','forward','each','true','false',NULL,NULL,'space',NULL,NULL,NULL),
 ('space_terminal','1','1','parent','forward','terminal','true','false',NULL,NULL,'space',NULL,NULL,NULL),
 ('lineage','1','1','parent','forward','each','true','true',NULL,NULL,NULL,NULL,NULL,NULL),
 ('visibility_parent_alternatives','1','1','parent','forward','each','false','false',NULL,NULL,NULL,NULL,NULL,NULL),
 ('visibility_parent_alternatives','2','1','parent','forward','each','true','false',NULL,NULL,'space',NULL,NULL,74),
 ('visibility_parent_alternatives','3','1','parent','forward','terminal','true','false',NULL,NULL,'space',NULL,NULL,74),
 ('combined_stop','1','1','parent','forward','terminal','true','false',NULL,NULL,'space',NULL,NULL,75),
 ('forum','1','1','parent','forward','nearest','true','false',NULL,NULL,'forum',NULL,NULL,NULL),
 ('host','1','1','reference','forward','each','false','false','host',NULL,NULL,NULL,NULL,NULL),
 ('account','1','1','parent','backward','each','false','false',NULL,NULL,'account',NULL,76,NULL),
 ('account','2','1','parent','forward','each','false','false',NULL,NULL,'account',NULL,77,NULL),
 ('account','3','1','parent','forward','each','false','false',NULL,NULL,'virtual_contributor',NULL,78,NULL),
 ('account','3','2','parent','forward','each','false','false',NULL,NULL,'account',NULL,NULL,NULL),
 ('host_community','1','1','parent','forward','nearest','true','false',NULL,NULL,'account',NULL,NULL,NULL),
 ('host_community','1','2','reference','backward','each','false','false','host',NULL,NULL,NULL,NULL,NULL),
 ('applicant','1','1','reference','forward','each','false','false','addressee',NULL,NULL,NULL,NULL,NULL),
 ('invited_account','1','1','reference','forward','each','false','false','addressee',NULL,NULL,NULL,NULL,76),
 ('invited_account','1','2','parent','backward','each','false','false',NULL,NULL,'account',NULL,NULL,NULL),
 ('invited_account','2','1','reference','forward','each','false','false','addressee',NULL,NULL,NULL,NULL,79),
 ('invited_account','2','2','parent','forward','each','false','false',NULL,NULL,'account',NULL,NULL,NULL),
 ('invitation_account','1','1','parent','backward','each','false','false',NULL,NULL,'membership_request',NULL,NULL,80),
 ('invitation_account','1','2','reference','forward','each','false','false','addressee',NULL,NULL,NULL,NULL,81),
 ('invitation_account','1','3','parent','backward','each','false','false',NULL,NULL,'account',NULL,NULL,NULL),
 ('invitation_account','2','1','parent','backward','each','false','false',NULL,NULL,'membership_request',NULL,NULL,80),
 ('invitation_account','2','2','reference','forward','each','false','false','addressee',NULL,NULL,NULL,NULL,79),
 ('invitation_account','2','3','parent','forward','each','false','false',NULL,NULL,'account',NULL,NULL,NULL),
 ('member_space','1','1','credential','forward','each','false','false',NULL,'member','space',NULL,NULL,NULL),
 ('associate_org','1','1','credential','forward','each','false','false',NULL,'associate','organization',NULL,NULL,NULL),
 ('trusted_org','1','1','reference','forward','each','false','false','trusted_org',NULL,'organization',NULL,NULL,NULL),
 ('space','1','1','parent','forward','nearest','true','false',NULL,NULL,'space',NULL,NULL,NULL),
 ('content_terminal','1','1','parent','forward','terminal','true','false',NULL,NULL,NULL,NULL,NULL,83),
 ('lead_space','1','1','credential','forward','each','false','false',NULL,'lead','space',NULL,NULL,NULL),
 ('hosted_space','1','1','credential','forward','each','false','false',NULL,'owner','account',NULL,NULL,NULL),
 ('hosted_space','1','2','reference','backward','each','false','false','host',NULL,'space',NULL,NULL,NULL),
 ('platform_child','1','1','parent','forward','nearest','true','true',NULL,NULL,NULL,'platform',NULL,NULL);
-- END GENERATED SEED --

-- Row-dependent DDL: runs after the seed rows it reads.
DO $$
DECLARE reference_ uuid:=public.link_protocol_role('reference');
 mxc_ uuid:=public.link_protocol_role('mxc'); avatar_ uuid:=public.link_protocol_role('mxc_avatar');
BEGIN
 EXECUTE format('ALTER TABLE link ALTER COLUMN role SET DEFAULT %L::uuid',reference_);
 EXECUTE format('CREATE UNIQUE INDEX uq_link_mxc_uri ON link(uri) WHERE role IN (%L::uuid,%L::uuid)',mxc_,avatar_);
 EXECUTE format('CREATE UNIQUE INDEX uq_link_mxc_avatar_owner_file ON link(owner_entity_id,file_id,role) WHERE role=%L::uuid',avatar_);
 EXECUTE format('ALTER TABLE link ADD CONSTRAINT link_mxc_location CHECK (role NOT IN (%L::uuid,%L::uuid) OR (file_id IS NOT NULL AND uri ~ %L))',mxc_,avatar_,'^mxc://[^/[:space:]]+/[^/[:space:]]+$');
 EXECUTE format('ALTER TABLE link ADD CONSTRAINT link_mxc_avatar_identity CHECK (role<>%L::uuid OR split_part(uri,''/'',4)=id::text)',avatar_);
END $$;

DO $$ DECLARE target regclass;
BEGIN
 FOR target IN SELECT DISTINCT t.tgrelid AS id FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid
 WHERE c.relnamespace='public'::regnamespace AND c.relkind IN ('r','p')
   AND NOT t.tgisinternal AND (t.tgtype & 1)=1
 UNION SELECT to_regclass(format('public.%I',specialization_table))
 FROM entity_type_config WHERE specialization_table IS NOT NULL LOOP
   IF target IS NULL THEN RAISE EXCEPTION 'undeclared specialization table'; END IF;
   -- this block runs after the seed, so tables that already reject truncation keep their one trigger.
   CONTINUE WHEN EXISTS(SELECT FROM pg_trigger p JOIN pg_proc f ON f.oid=p.tgfoid
     WHERE p.tgrelid=target AND f.proname='reject_truncate');
   EXECUTE format('CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON %s FOR EACH STATEMENT EXECUTE FUNCTION reject_truncate()',target);
 END LOOP;
END $$;

REVOKE ALL ON FUNCTION public.trg_link_role() FROM PUBLIC;


DO $$ DECLARE target regclass;
BEGIN
 FOR target IN SELECT DISTINCT t.tgrelid FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid
  WHERE c.relnamespace='public'::regnamespace AND NOT t.tgisinternal AND (t.tgtype&1)=1
   AND NOT EXISTS(SELECT 1 FROM pg_trigger p JOIN pg_proc f ON f.oid=p.tgfoid
    WHERE p.tgrelid=t.tgrelid AND f.proname='reject_truncate') LOOP
  EXECUTE format('CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON %s FOR EACH STATEMENT EXECUTE FUNCTION reject_truncate()',target);
 END LOOP;
END $$;

-- Fixed effective-actor document. Source values never confer permission.

