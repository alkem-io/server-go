-- Typed authorization vocabulary.
-- Legacy server f155cae222c89f06e2b2c6fad6ba84bf6d32937b,
--     src/common/enums/licensing.credential.based.credential.type.ts,
--     blob 99856bd6989bed876dbb853ea7e5aa46eaf58ed4. CredentialType composes
--     this enum with AuthorizationCredential (credential.type.ts blob
--     432bc54d8018d2b5eb63eb85cf7ef58be1ae1335); issuer blob
--     1eac13ef77d0ca3161e4b7c8d470e014a1422103 forwards type/resource/expiry.
-- Enum membership supplies vocabulary only: no Held, entity wrapper, edge,
-- predicate, default, policy or physical binding is installed by these types.
-- Frozen/canonical names are distinct unless separately lowered by reviewed
-- declaration writers. Raw Held namespaces are never merged by this unit.
-- Dynamic source table-kind and platform:<role>:<privilege> fact names require
-- explicit source data/lowering; this unit does not guess their finite values.

CREATE TYPE public.authz_entity_type AS ENUM (
  'platform','user','organization','virtual_contributor','service_actor','guest','parked_actor','account','space',
  'post','document','room','template','tombstone','membership_request','innovation_pack','innovation_hub','forum',
  'forum_category','knowledge_base','ai_persona','messaging','ai_server','licensing','anonymous','tombstones'
);

CREATE TYPE public.authz_entity_kind AS ENUM (
  'vc','assistant','service','bot','space','post','document','guidelines','response_default','classification',
  'comments','updates','direct','group','text','link','cta','gallery','poll','event','contributors','spaces','task',
  'form','form_response','excalidraw','richtext','office_text','office_sheet','office_slides','office_drawing',
  'pdf','membership_application','membership_invitation','platform_invitation','membership_offer'
);

CREATE TYPE public.authz_relation AS ENUM (
  'admin','associate','audit-reader','content-full-access','document-initializer','feature-beta-tester',
  'feature-organization-creator','feature-vc-campaign','feature-virtual-assistant','guest-contributor',
  'guest-viewer','invitee','inviter','lead','license-manager','member','operations-admin','owner','resource-admin',
  'roles-admin','settings-admin','spaces-reader','support','users-admin'
);

-- Raw-role admission is an explicit subset of the SAME algebra enum.
-- Canonical CAR roles and retained source roles are admitted here. The legacy import
-- lowered recognized legacy source strings before this typed boundary.
CREATE DOMAIN public.authz_credential_role AS public.authz_relation
  CHECK (VALUE IN (
    'admin','associate','audit-reader','content-full-access','document-initializer','feature-beta-tester',
    'feature-organization-creator','feature-vc-campaign','feature-virtual-assistant','guest-contributor',
    'guest-viewer','invitee','inviter','lead','license-manager','member','operations-admin','owner',
    'resource-admin','roles-admin','settings-admin','spaces-reader','support','users-admin'
  ));

CREATE TYPE public.authz_edge_name AS ENUM (
  'auth_source','creator','root','ancestors','parent_spaces','space_terminal','lineage',
  'visibility_parent_alternatives','combined_stop','forum','host','account','host_community','applicant',
  'invited_account','invitation_account','member_space','associate_org','trusted_org'
);

CREATE TYPE public.authz_fact_name AS ENUM (
  'visibility','parent_rights_policy','discussion_privacy','allow_subspaces','allow_callouts','inherit_membership',
  'allow_platform_support_as_admin','membership_policy','subspace_invites','allow_guests','who_may_read',
  'contents_visible','draft_filter','content_update','comments_enabled','task_board','lifecycle_state'
);

-- No physical binding has been issued. Empty vocabulary is intentional:
-- registry definitions cannot name a binding until its source-backed ABI lands.
-- The count uses the canonical repaired hierarchy, never a level mirror.
-- authz_fact_binding is dropped.
