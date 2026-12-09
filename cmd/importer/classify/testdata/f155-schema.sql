-- f155 legacy schema (DDL only, no rows): pg_dump --schema-only --no-owner --no-privileges --no-comments of a
-- deploy/import/restore-f155.sh restore (sealed archive 8208d148...3d51 + f155-replay.sql); psql meta-commands removed.
--
-- PostgreSQL database dump
--


-- Dumped from database version 18.6 (Debian 18.6-1.pgdg13+2)
-- Dumped by pg_dump version 18.6 (Debian 18.6-1.pgdg13+2)

SET statement_timeout = 0;
SET lock_timeout = 0;
SET idle_in_transaction_session_timeout = 0;
SET transaction_timeout = 0;
SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;
SELECT pg_catalog.set_config('search_path', '', false);
SET check_function_bodies = false;
SET xmloption = content;
SET client_min_messages = warning;
SET row_security = off;

--
-- Name: uuid-ossp; Type: EXTENSION; Schema: -; Owner: -
--

CREATE EXTENSION IF NOT EXISTS "uuid-ossp" WITH SCHEMA public;


--
-- Name: actor_type_enum; Type: TYPE; Schema: public; Owner: -
--

CREATE TYPE public.actor_type_enum AS ENUM (
    'user',
    'organization',
    'virtual-contributor',
    'space',
    'account',
    'virtual-assistant'
);


--
-- Name: platform_audit_category; Type: TYPE; Schema: public; Owner: -
--

CREATE TYPE public.platform_audit_category AS ENUM (
    'email_change',
    'password_change',
    'platform_operations',
    'mcp_api_key',
    'account_deletion',
    'platform_role_assignment',
    'platform_user_record',
    'platform_configuration',
    'platform_resource',
    'organization_administration',
    'matrix_session'
);


--
-- Name: platform_audit_initiator_role; Type: TYPE; Schema: public; Owner: -
--

CREATE TYPE public.platform_audit_initiator_role AS ENUM (
    'self',
    'platform_admin',
    'system',
    'service',
    'platform_roles_admin',
    'platform_content_full_access',
    'platform_resource_admin',
    'platform_settings_admin',
    'platform_operations_admin',
    'platform_users_admin',
    'platform_support',
    'platform_license_manager',
    'platform_spaces_reader',
    'platform_audit_reader'
);


--
-- Name: platform_audit_outcome; Type: TYPE; Schema: public; Owner: -
--

CREATE TYPE public.platform_audit_outcome AS ENUM (
    'commit_started',
    'committed',
    'rolled_back',
    'drift_detected',
    'drift_resolved',
    'drift_resolution_failed',
    'security_signal_failed',
    'new_address_notification_failed',
    'global_admin_notification_failed',
    'space_admin_notification_failed',
    'session_invalidation_failed',
    'rejected_validation',
    'rejected_conflict',
    'observed',
    'operation_succeeded',
    'operation_failed',
    'key_minted',
    'key_revoked',
    'account_deleted',
    'identity_deletion_completed',
    'identity_deletion_failed',
    'file_bytes_cleanup_completed',
    'file_bytes_cleanup_failed',
    'session_revocation_completed',
    'role_granted',
    'role_revoked',
    'role_grant_rejected',
    'service_profile_changed',
    'configuration_changed',
    'resource_moved',
    'resource_deleted',
    'visibility_changed',
    'license_assigned',
    'license_revoked',
    'identity_deleted',
    'account_reset'
);


--
-- Name: profile_type_enum; Type: TYPE; Schema: public; Owner: -
--

CREATE TYPE public.profile_type_enum AS ENUM (
    'space-about',
    'innovation-flow',
    'callout-framing',
    'knowledge-base',
    'post',
    'contribution-link',
    'whiteboard',
    'memo',
    'discussion',
    'organization',
    'user-group',
    'user',
    'innovation-hub',
    'calendar-event',
    'innovation-pack',
    'template',
    'community-guidelines',
    'virtual-contributor',
    'virtual-persona',
    'space',
    'account',
    'collabora-document'
);


--
-- Name: signing_attempt_status_enum; Type: TYPE; Schema: public; Owner: -
--

CREATE TYPE public.signing_attempt_status_enum AS ENUM (
    'pending',
    'signed',
    'cancelled',
    'failed',
    'expired'
);


SET default_tablespace = '';

SET default_table_access_method = heap;

--
-- Name: _agent_backup_account; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public._agent_backup_account (
    id uuid,
    "agentId" uuid
);


--
-- Name: _agent_backup_organization; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public._agent_backup_organization (
    id uuid,
    "agentId" uuid
);


--
-- Name: _agent_backup_space; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public._agent_backup_space (
    id uuid,
    "agentId" uuid
);


--
-- Name: _agent_backup_user; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public._agent_backup_user (
    id uuid,
    "agentId" uuid
);


--
-- Name: _agent_backup_virtual_contributor; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public._agent_backup_virtual_contributor (
    id uuid,
    "agentId" uuid
);


--
-- Name: _agent_table_backup; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public._agent_table_backup (
    id uuid,
    "createdDate" timestamp with time zone,
    "updatedDate" timestamp with time zone,
    version integer,
    type character varying(128),
    "authorizationId" uuid
);


--
-- Name: _auth_profile_backup_account; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public._auth_profile_backup_account (
    id uuid,
    "authorizationId" uuid
);


--
-- Name: _auth_profile_backup_organization; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public._auth_profile_backup_organization (
    id uuid,
    "authorizationId" uuid,
    "profileId" uuid
);


--
-- Name: _auth_profile_backup_space; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public._auth_profile_backup_space (
    id uuid,
    "authorizationId" uuid
);


--
-- Name: _auth_profile_backup_user; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public._auth_profile_backup_user (
    id uuid,
    "authorizationId" uuid,
    "profileId" uuid
);


--
-- Name: _auth_profile_backup_virtual_contributor; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public._auth_profile_backup_virtual_contributor (
    id uuid,
    "authorizationId" uuid,
    "profileId" uuid
);


--
-- Name: _invitation_contributor_type_backup; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public._invitation_contributor_type_backup (
    id uuid,
    "invitedContributorID" uuid,
    "contributorType" character varying(128)
);


--
-- Name: account; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.account (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    account_type character varying(128),
    "externalSubscriptionID" character varying(128),
    "baselineLicensePlan" jsonb NOT NULL,
    "licenseId" uuid,
    "storageAggregatorId" uuid
);


--
-- Name: activity; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.activity (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "rowId" integer NOT NULL,
    "triggeredBy" uuid NOT NULL,
    "resourceID" uuid NOT NULL,
    "parentID" uuid,
    "collaborationID" uuid NOT NULL,
    "messageID" character varying(44),
    visibility boolean NOT NULL,
    description character varying(512),
    type character varying(128) NOT NULL
);


--
-- Name: activity_rowId_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public."activity_rowId_seq"
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: activity_rowId_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public."activity_rowId_seq" OWNED BY public.activity."rowId";


--
-- Name: actor; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.actor (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    type public.actor_type_enum NOT NULL,
    "profileId" uuid,
    "authorizationId" uuid,
    "nameID" character varying(36) NOT NULL
);


--
-- Name: ai_persona; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.ai_persona (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    engine character varying(128) NOT NULL,
    prompt text NOT NULL,
    "externalConfig" text,
    "bodyOfKnowledgeLastUpdated" timestamp without time zone,
    "promptGraph" jsonb,
    "authorizationId" uuid,
    "aiServerId" uuid
);


--
-- Name: ai_server; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.ai_server (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "authorizationId" uuid
);


--
-- Name: application; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.application (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "authorizationId" uuid,
    "lifecycleId" uuid,
    "userId" uuid,
    "roleSetId" uuid
);


--
-- Name: application_questions; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.application_questions (
    "applicationId" uuid NOT NULL,
    "nvpId" uuid NOT NULL
);


--
-- Name: authorization_policy; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.authorization_policy (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "credentialRules" jsonb NOT NULL,
    "privilegeRules" jsonb NOT NULL,
    type character varying(128) NOT NULL,
    "parentAuthorizationPolicyId" uuid
);


--
-- Name: calendar; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.calendar (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "authorizationId" uuid
);


--
-- Name: calendar_event; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.calendar_event (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "nameID" character varying(36) NOT NULL,
    type character varying(128) NOT NULL,
    "createdBy" uuid NOT NULL,
    "startDate" timestamp without time zone NOT NULL,
    "wholeDay" boolean NOT NULL,
    "multipleDays" boolean NOT NULL,
    "durationMinutes" integer NOT NULL,
    "durationDays" integer,
    "visibleOnParentCalendar" boolean NOT NULL,
    "authorizationId" uuid,
    "profileId" uuid,
    "commentsId" uuid,
    "calendarId" uuid
);


--
-- Name: callout; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.callout (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "nameID" character varying(36) NOT NULL,
    "isTemplate" boolean DEFAULT false NOT NULL,
    "createdBy" uuid,
    settings jsonb NOT NULL,
    "sortOrder" integer NOT NULL,
    "publishedBy" uuid,
    "publishedDate" timestamp without time zone,
    "authorizationId" uuid,
    "framingId" uuid,
    "classificationId" uuid,
    "contributionDefaultsId" uuid,
    "commentsId" uuid,
    "calloutsSetId" uuid
);


--
-- Name: callout_contribution; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.callout_contribution (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "createdBy" uuid,
    type character varying(128) DEFAULT 'post'::character varying NOT NULL,
    "sortOrder" integer NOT NULL,
    "authorizationId" uuid,
    "whiteboardId" uuid,
    "memoId" uuid,
    "postId" uuid,
    "linkId" uuid,
    "calloutId" uuid,
    "collaboraDocumentId" uuid,
    "classificationId" uuid
);


--
-- Name: callout_contribution_defaults; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.callout_contribution_defaults (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "defaultDisplayName" text,
    "postDescription" text,
    "whiteboardContent" text
);


--
-- Name: callout_form; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.callout_form (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    questions jsonb NOT NULL,
    visibility character varying(128) DEFAULT 'admins'::character varying NOT NULL,
    "responseMode" character varying(128) DEFAULT 'single'::character varying NOT NULL,
    state character varying(128) DEFAULT 'open'::character varying NOT NULL,
    title character varying(512),
    description character varying(2048),
    "defaultCollapsed" boolean,
    "framingId" uuid NOT NULL
);


--
-- Name: callout_form_response; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.callout_form_response (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "rowId" integer NOT NULL,
    "formId" uuid NOT NULL,
    "createdBy" uuid,
    answers jsonb NOT NULL
);


--
-- Name: callout_form_response_rowId_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public."callout_form_response_rowId_seq"
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: callout_form_response_rowId_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public."callout_form_response_rowId_seq" OWNED BY public.callout_form_response."rowId";


--
-- Name: callout_framing; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.callout_framing (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    type character varying(128) DEFAULT 'none'::character varying NOT NULL,
    "authorizationId" uuid,
    "profileId" uuid,
    "whiteboardId" uuid,
    "linkId" uuid,
    "memoId" uuid,
    "mediaGalleryId" uuid,
    "pollId" uuid,
    "collaboraDocumentId" uuid
);


--
-- Name: callouts_set; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.callouts_set (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    type character varying(128) NOT NULL,
    "authorizationId" uuid,
    "tagsetTemplateSetId" uuid
);


--
-- Name: classification; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.classification (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "authorizationId" uuid
);


--
-- Name: classification_entry; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.classification_entry (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer DEFAULT 1 NOT NULL,
    "displayLabel" character varying(128) NOT NULL,
    cardinality character varying(128) NOT NULL,
    "valueSet" jsonb NOT NULL,
    "selectedValueIDs" jsonb DEFAULT '[]'::jsonb NOT NULL,
    display boolean DEFAULT true NOT NULL,
    "sortOrder" integer NOT NULL,
    "spaceAboutId" uuid
);


--
-- Name: collabora_document; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.collabora_document (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "documentType" character varying(128) NOT NULL,
    "createdBy" uuid,
    "authorizationId" uuid,
    "profileId" uuid,
    "documentId" uuid,
    "originalMimeType" character varying(128) NOT NULL
);


--
-- Name: collaboration; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.collaboration (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "isTemplate" boolean DEFAULT false NOT NULL,
    "authorizationId" uuid,
    "calloutsSetId" uuid,
    "timelineId" uuid,
    "innovationFlowId" uuid,
    "licenseId" uuid
);


--
-- Name: communication; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.communication (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "spaceID" character varying(36) NOT NULL,
    "displayName" character varying NOT NULL,
    "authorizationId" uuid,
    "updatesId" uuid
);


--
-- Name: community; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.community (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "parentID" character varying(36) NOT NULL,
    "authorizationId" uuid,
    "communicationId" uuid,
    "roleSetId" uuid
);


--
-- Name: community_guidelines; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.community_guidelines (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "authorizationId" uuid,
    "profileId" uuid
);


--
-- Name: conversation; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.conversation (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "authorizationId" uuid,
    "messagingId" uuid,
    "roomId" uuid,
    "storageAggregatorId" uuid
);


--
-- Name: conversation_membership; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.conversation_membership (
    "conversationId" uuid NOT NULL,
    "createdAt" timestamp with time zone DEFAULT now() NOT NULL,
    "actorId" uuid NOT NULL
);


--
-- Name: credential; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.credential (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "resourceID" character varying(36) NOT NULL,
    type character varying(128) NOT NULL,
    issuer uuid,
    expires timestamp without time zone,
    "actorId" uuid
);


--
-- Name: device_push_token; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.device_push_token (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    token character varying(512) NOT NULL,
    platform character varying(128) NOT NULL,
    "userId" uuid NOT NULL
);


--
-- Name: discussion; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.discussion (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "nameID" character varying(36) NOT NULL,
    category text NOT NULL,
    "createdBy" uuid NOT NULL,
    privacy character varying(255) DEFAULT 'authenticated'::character varying NOT NULL,
    "authorizationId" uuid,
    "profileId" uuid,
    "commentsId" uuid,
    "forumId" uuid
);


--
-- Name: file; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.file (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "createdBy" uuid,
    "displayName" character varying(512) NOT NULL,
    "mimeType" character varying(128) NOT NULL,
    size integer NOT NULL,
    "externalID" character varying(128) NOT NULL,
    "temporaryLocation" boolean DEFAULT false NOT NULL,
    "authorizationId" uuid,
    "storageBucketId" uuid,
    "tagsetId" uuid,
    content_metadata jsonb DEFAULT '{}'::jsonb NOT NULL,
    "externalReference" character varying(256)
);


--
-- Name: file_backup_outbox; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.file_backup_outbox (
    id bigint NOT NULL,
    "fileId" uuid NOT NULL,
    "externalID" character varying(128) NOT NULL,
    priority smallint DEFAULT 0 NOT NULL,
    status character varying(16) DEFAULT 'pending'::character varying NOT NULL,
    attempts integer DEFAULT 0 NOT NULL,
    deliveries integer DEFAULT 0 NOT NULL,
    "lastError" text,
    "createdBy" uuid,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    size bigint DEFAULT 0 NOT NULL,
    "claimedAt" timestamp with time zone,
    "visibleAt" timestamp with time zone
);


--
-- Name: file_backup_outbox_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

ALTER TABLE public.file_backup_outbox ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME public.file_backup_outbox_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);


--
-- Name: form; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.form (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    questions text NOT NULL,
    description text NOT NULL
);


--
-- Name: forum; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.forum (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "discussionCategories" text NOT NULL,
    "authorizationId" uuid
);


--
-- Name: in_app_notification; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.in_app_notification (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "rowId" integer NOT NULL,
    type character varying(128) NOT NULL,
    state character varying(128) NOT NULL,
    category character varying(128) NOT NULL,
    "triggeredAt" timestamp without time zone NOT NULL,
    "triggeredByID" uuid,
    "receiverID" uuid NOT NULL,
    payload jsonb NOT NULL,
    "spaceID" uuid,
    "organizationID" uuid,
    "userID" uuid,
    "applicationID" uuid,
    "invitationID" uuid,
    "calloutID" uuid,
    "contributionID" uuid,
    "roomID" uuid,
    "messageID" character varying(44),
    "calendarEventID" uuid,
    "contributorActorId" uuid
);


--
-- Name: in_app_notification_rowId_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public."in_app_notification_rowId_seq"
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: in_app_notification_rowId_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public."in_app_notification_rowId_seq" OWNED BY public.in_app_notification."rowId";


--
-- Name: innovation_flow; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.innovation_flow (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "currentStateID" uuid,
    settings jsonb NOT NULL,
    "authorizationId" uuid,
    "profileId" uuid,
    "flowStatesTagsetTemplateId" uuid
);


--
-- Name: innovation_flow_state; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.innovation_flow_state (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "displayName" text NOT NULL,
    description text,
    settings jsonb NOT NULL,
    "sortOrder" integer NOT NULL,
    "authorizationId" uuid,
    "innovationFlowId" uuid,
    "defaultCalloutTemplateId" uuid
);


--
-- Name: innovation_hub; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.innovation_hub (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "nameID" character varying(36) NOT NULL,
    subdomain character varying(63) NOT NULL,
    type character varying NOT NULL,
    "spaceVisibilityFilter" character varying(255),
    "spaceListFilter" text,
    "listedInStore" boolean NOT NULL,
    "searchVisibility" character varying(128) DEFAULT 'account'::character varying NOT NULL,
    "authorizationId" uuid,
    "profileId" uuid,
    "accountId" uuid,
    "innovationPackListFilter" text,
    "virtualContributorListFilter" text
);


--
-- Name: innovation_pack; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.innovation_pack (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "nameID" character varying(36) NOT NULL,
    "listedInStore" boolean NOT NULL,
    "searchVisibility" character varying(36) DEFAULT 'account'::character varying NOT NULL,
    "authorizationId" uuid,
    "profileId" uuid,
    "accountId" uuid,
    "templatesSetId" uuid,
    "rowId" integer NOT NULL
);


--
-- Name: innovation_pack_rowId_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public."innovation_pack_rowId_seq"
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: innovation_pack_rowId_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public."innovation_pack_rowId_seq" OWNED BY public.innovation_pack."rowId";


--
-- Name: invitation; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.invitation (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "invitedActorId" uuid NOT NULL,
    "createdBy" uuid,
    "welcomeMessage" character varying(8192),
    "invitedToParent" boolean DEFAULT false NOT NULL,
    "extraRoles" text NOT NULL,
    "authorizationId" uuid,
    "lifecycleId" uuid,
    "roleSetId" uuid,
    "suggestedLanguage" character varying(16)
);


--
-- Name: knowledge_base; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.knowledge_base (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "authorizationId" uuid,
    "profileId" uuid,
    "calloutsSetId" uuid
);


--
-- Name: library; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.library (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "authorizationId" uuid
);


--
-- Name: license; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.license (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    type character varying(128) NOT NULL,
    "authorizationId" uuid
);


--
-- Name: license_entitlement; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.license_entitlement (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    type character varying(128) NOT NULL,
    "dataType" character varying(128) NOT NULL,
    "limit" integer NOT NULL,
    enabled boolean NOT NULL,
    "licenseId" uuid
);


--
-- Name: license_plan; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.license_plan (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    name text NOT NULL,
    enabled boolean DEFAULT true NOT NULL,
    "sortOrder" integer NOT NULL,
    "pricePerMonth" numeric(10,2),
    "isFree" boolean DEFAULT false NOT NULL,
    "trialEnabled" boolean DEFAULT false NOT NULL,
    "requiresPaymentMethod" boolean DEFAULT false NOT NULL,
    "requiresContactSupport" boolean DEFAULT false NOT NULL,
    "licenseCredential" text NOT NULL,
    type character varying(128) NOT NULL,
    "assignToNewOrganizationAccounts" boolean DEFAULT false NOT NULL,
    "assignToNewUserAccounts" boolean DEFAULT false NOT NULL,
    "licensingFrameworkId" uuid
);


--
-- Name: license_policy; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.license_policy (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "credentialRules" jsonb NOT NULL,
    "authorizationId" uuid
);


--
-- Name: licensing_framework; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.licensing_framework (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "authorizationId" uuid,
    "licensePolicyId" uuid
);


--
-- Name: lifecycle; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.lifecycle (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "machineState" text
);


--
-- Name: link; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.link (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    uri text NOT NULL,
    "authorizationId" uuid,
    "profileId" uuid
);


--
-- Name: location; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.location (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    city character varying(128),
    country character varying(128),
    "addressLine1" character varying(512),
    "addressLine2" character varying(512),
    "stateOrProvince" character varying(128),
    "postalCode" character varying(128),
    "geoLocation" jsonb NOT NULL
);


--
-- Name: mcp_api_key; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.mcp_api_key (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp without time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp without time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "keyHash" character varying(128) NOT NULL,
    name character varying(128) NOT NULL,
    description character varying(512),
    "userId" uuid,
    scopes jsonb NOT NULL,
    "expiresAt" timestamp without time zone,
    "lastUsedAt" timestamp without time zone,
    "lastUsedFromIp" character varying(45),
    "isActive" boolean NOT NULL,
    "actorId" uuid
);


--
-- Name: media_gallery; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.media_gallery (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "createdBy" uuid,
    "authorizationId" uuid,
    "storageBucketId" uuid
);


--
-- Name: memo; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.memo (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "nameID" character varying(36) NOT NULL,
    content bytea,
    "createdBy" uuid,
    "contentUpdatePolicy" character varying(128) NOT NULL,
    "authorizationId" uuid,
    "profileId" uuid,
    "contentPointer" character varying(512),
    "contentVersion" integer,
    migrated boolean DEFAULT true NOT NULL
);


--
-- Name: messaging; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.messaging (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "authorizationId" uuid
);


--
-- Name: migrations_typeorm; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.migrations_typeorm (
    id integer NOT NULL,
    "timestamp" bigint NOT NULL,
    name character varying NOT NULL
);


--
-- Name: migrations_typeorm_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public.migrations_typeorm_id_seq
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: migrations_typeorm_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public.migrations_typeorm_id_seq OWNED BY public.migrations_typeorm.id;


--
-- Name: nvp; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.nvp (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    name character varying(512) NOT NULL,
    value character varying(512) NOT NULL,
    "sortOrder" integer NOT NULL
);


--
-- Name: organization; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.organization (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "accountID" uuid NOT NULL,
    settings jsonb NOT NULL,
    "rowId" integer NOT NULL,
    "legalEntityName" character varying DEFAULT ''::character varying NOT NULL,
    domain character varying DEFAULT ''::character varying NOT NULL,
    website character varying DEFAULT ''::character varying NOT NULL,
    "contactEmail" character varying DEFAULT ''::character varying NOT NULL,
    "verificationId" uuid,
    "storageAggregatorId" uuid,
    "roleSetId" uuid
);


--
-- Name: organization_rowId_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public."organization_rowId_seq"
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: organization_rowId_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public."organization_rowId_seq" OWNED BY public.organization."rowId";


--
-- Name: organization_verification; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.organization_verification (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "organizationID" character varying(36) NOT NULL,
    status character varying(128) DEFAULT 'not-verified'::character varying NOT NULL,
    "authorizationId" uuid,
    "lifecycleId" uuid
);


--
-- Name: platform; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.platform (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    settings jsonb NOT NULL,
    "wellKnownVirtualContributors" jsonb NOT NULL,
    "authorizationId" uuid,
    "forumId" uuid,
    "libraryId" uuid,
    "templatesManagerId" uuid,
    "storageAggregatorId" uuid,
    "licensingFrameworkId" uuid,
    "roleSetId" uuid,
    "messagingId" uuid
);


--
-- Name: platform_audit_entry; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.platform_audit_entry (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer DEFAULT 1 NOT NULL,
    "rowId" integer NOT NULL,
    category public.platform_audit_category NOT NULL,
    "subjectUserId" uuid,
    "initiatorUserId" uuid,
    "initiatorRole" public.platform_audit_initiator_role NOT NULL,
    outcome public.platform_audit_outcome NOT NULL,
    "failureReason" character varying(128),
    "correlationId" uuid,
    details jsonb,
    "subjectOrganizationId" uuid
);


--
-- Name: platform_audit_entry_rowId_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public."platform_audit_entry_rowId_seq"
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: platform_audit_entry_rowId_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public."platform_audit_entry_rowId_seq" OWNED BY public.platform_audit_entry."rowId";


--
-- Name: platform_invitation; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.platform_invitation (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "roleSetInvitedToParent" boolean DEFAULT false NOT NULL,
    "roleSetExtraRoles" text NOT NULL,
    email character varying(128) NOT NULL,
    "firstName" character varying(128),
    "lastName" character varying(128),
    "createdBy" uuid NOT NULL,
    "welcomeMessage" character varying(8192),
    "profileCreated" boolean DEFAULT false NOT NULL,
    "authorizationId" uuid,
    "roleSetId" uuid,
    "suggestedLanguage" character varying(16)
);


--
-- Name: poll; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.poll (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    title character varying(512) NOT NULL,
    status character varying(128) NOT NULL,
    settings jsonb NOT NULL,
    deadline timestamp with time zone,
    "authorizationId" uuid
);


--
-- Name: poll_option; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.poll_option (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    text character varying(512) NOT NULL,
    "sortOrder" integer NOT NULL,
    "pollId" uuid NOT NULL
);


--
-- Name: poll_vote; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.poll_vote (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "createdBy" uuid NOT NULL,
    "selectedOptionIds" jsonb NOT NULL,
    "pollId" uuid NOT NULL
);


--
-- Name: post; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.post (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "nameID" character varying(36) NOT NULL,
    "createdBy" uuid NOT NULL,
    "authorizationId" uuid,
    "profileId" uuid,
    "commentsId" uuid
);


--
-- Name: profile; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.profile (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "displayName" text NOT NULL,
    tagline text,
    description text,
    type public.profile_type_enum NOT NULL,
    "authorizationId" uuid,
    "locationId" uuid,
    "storageBucketId" uuid
);


--
-- Name: push_subscription; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.push_subscription (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp without time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp without time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    endpoint character varying(2048) NOT NULL,
    p256dh character varying(512) NOT NULL,
    auth character varying(512) NOT NULL,
    status character varying(128) NOT NULL,
    "userAgent" character varying(512),
    "lastActiveDate" timestamp without time zone,
    "userId" uuid NOT NULL
);


--
-- Name: query-result-cache; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public."query-result-cache" (
    id integer NOT NULL,
    identifier character varying,
    "time" bigint NOT NULL,
    duration integer NOT NULL,
    query text NOT NULL,
    result text NOT NULL
);


--
-- Name: query-result-cache_id_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public."query-result-cache_id_seq"
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: query-result-cache_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public."query-result-cache_id_seq" OWNED BY public."query-result-cache".id;


--
-- Name: reaction; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.reaction (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    type character varying(32) NOT NULL,
    "entityID" uuid NOT NULL,
    "createdBy" uuid NOT NULL,
    emoji character varying(32) NOT NULL
);


--
-- Name: reference; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.reference (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    name character varying NOT NULL,
    uri text NOT NULL,
    description text,
    "authorizationId" uuid,
    "profileId" uuid
);


--
-- Name: role; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.role (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    name character varying(128) NOT NULL,
    credential jsonb NOT NULL,
    "parentCredentials" jsonb NOT NULL,
    "requiresEntryRole" boolean NOT NULL,
    "requiresSameRoleInParentRoleSet" boolean NOT NULL,
    "userPolicy" jsonb NOT NULL,
    "organizationPolicy" jsonb NOT NULL,
    "virtualContributorPolicy" jsonb NOT NULL,
    "roleSetId" uuid
);


--
-- Name: role_set; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.role_set (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "entryRoleName" character varying(128) NOT NULL,
    type character varying(128) NOT NULL,
    "authorizationId" uuid,
    "licenseId" uuid,
    "applicationFormId" uuid,
    "parentRoleSetId" uuid
);


--
-- Name: room; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.room (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "messagesCount" integer NOT NULL,
    type character varying(128) NOT NULL,
    "displayName" character varying NOT NULL,
    "authorizationId" uuid,
    "vcData" jsonb DEFAULT '{}'::jsonb,
    "avatarUrl" character varying
);


--
-- Name: signing_attempt; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.signing_attempt (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer DEFAULT 1 NOT NULL,
    "memoId" uuid NOT NULL,
    "actorId" uuid NOT NULL,
    "contentSha256" character varying(64),
    "snapshotDocumentId" uuid,
    "correlationId" text,
    "expiresAt" timestamp with time zone,
    "clientStateHash" character varying(64),
    status public.signing_attempt_status_enum DEFAULT 'pending'::public.signing_attempt_status_enum NOT NULL,
    "signedDocumentId" uuid,
    "signerEvidence" jsonb
);


--
-- Name: space; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.space (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "rowId" integer NOT NULL,
    settings jsonb NOT NULL,
    "platformRolesAccess" jsonb NOT NULL,
    "levelZeroSpaceID" uuid,
    level integer NOT NULL,
    visibility character varying(128) NOT NULL,
    "parentSpaceId" uuid,
    "accountId" uuid,
    "collaborationId" uuid,
    "aboutId" uuid,
    "communityId" uuid,
    "storageAggregatorId" uuid,
    "templatesManagerId" uuid,
    "licenseId" uuid,
    "sortOrder" integer DEFAULT 0 NOT NULL,
    pinned boolean DEFAULT false NOT NULL
);


--
-- Name: space_about; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.space_about (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    why text,
    who text,
    "authorizationId" uuid,
    "profileId" uuid,
    "guidelinesId" uuid
);


--
-- Name: space_rowId_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public."space_rowId_seq"
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: space_rowId_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public."space_rowId_seq" OWNED BY public.space."rowId";


--
-- Name: storage_aggregator; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.storage_aggregator (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    type character varying(128),
    "authorizationId" uuid,
    "parentStorageAggregatorId" uuid,
    "directStorageId" uuid
);


--
-- Name: storage_bucket; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.storage_bucket (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "allowedMimeTypes" text NOT NULL,
    "maxFileSize" integer NOT NULL,
    "authorizationId" uuid,
    "storageAggregatorId" uuid
);


--
-- Name: tagset; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.tagset (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    name character varying(255) DEFAULT 'default'::character varying NOT NULL,
    type character varying(128) NOT NULL,
    tags text NOT NULL,
    "authorizationId" uuid,
    "profileId" uuid,
    "classificationId" uuid,
    "tagsetTemplateId" uuid
);


--
-- Name: tagset_template; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.tagset_template (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    name character varying(128) NOT NULL,
    type character varying(128) NOT NULL,
    "allowedValues" text NOT NULL,
    "defaultSelectedValue" character varying(255),
    "tagsetTemplateSetId" uuid
);


--
-- Name: tagset_template_set; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.tagset_template_set (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL
);


--
-- Name: template; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.template (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "nameID" character varying(36) NOT NULL,
    type character varying(128) NOT NULL,
    "postDefaultDescription" text,
    "authorizationId" uuid,
    "profileId" uuid,
    "templatesSetId" uuid,
    "communityGuidelinesId" uuid,
    "calloutId" uuid,
    "whiteboardId" uuid,
    "contentSpaceId" uuid,
    "rowId" integer NOT NULL,
    "classificationCardinality" character varying(128),
    "classificationValueSet" jsonb
);


--
-- Name: template_content_space; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.template_content_space (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "rowId" integer NOT NULL,
    settings jsonb NOT NULL,
    level integer NOT NULL,
    "authorizationId" uuid,
    "parentSpaceId" uuid,
    "collaborationId" uuid,
    "aboutId" uuid
);


--
-- Name: template_content_space_rowId_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public."template_content_space_rowId_seq"
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: template_content_space_rowId_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public."template_content_space_rowId_seq" OWNED BY public.template_content_space."rowId";


--
-- Name: template_default; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.template_default (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    type character varying(128) NOT NULL,
    "allowedTemplateType" character varying(128) NOT NULL,
    "authorizationId" uuid,
    "templatesManagerId" uuid,
    "templateId" uuid
);


--
-- Name: template_rowId_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public."template_rowId_seq"
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: template_rowId_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public."template_rowId_seq" OWNED BY public.template."rowId";


--
-- Name: templates_manager; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.templates_manager (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "authorizationId" uuid,
    "templatesSetId" uuid
);


--
-- Name: templates_set; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.templates_set (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "authorizationId" uuid
);


--
-- Name: timeline; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.timeline (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "authorizationId" uuid,
    "calendarId" uuid
);


--
-- Name: user; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public."user" (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "accountID" uuid NOT NULL,
    "rowId" integer NOT NULL,
    "firstName" character varying(128) NOT NULL,
    "lastName" character varying(128) NOT NULL,
    email character varying(512) NOT NULL,
    phone character varying(128),
    "serviceProfile" boolean NOT NULL,
    "settingsId" uuid,
    "storageAggregatorId" uuid,
    "authenticationID" uuid
);


--
-- Name: user_group; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.user_group (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "authorizationId" uuid,
    "profileId" uuid,
    "organizationId" uuid,
    "communityId" uuid
);


--
-- Name: user_rowId_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public."user_rowId_seq"
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: user_rowId_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public."user_rowId_seq" OWNED BY public."user"."rowId";


--
-- Name: user_settings; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.user_settings (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    communication jsonb NOT NULL,
    privacy jsonb NOT NULL,
    notification jsonb NOT NULL,
    "authorizationId" uuid,
    "homeSpace" jsonb DEFAULT '{"spaceID": null, "autoRedirect": false}'::jsonb NOT NULL,
    "designVersion" integer DEFAULT 2 NOT NULL,
    assistant jsonb DEFAULT '{"enabledCapabilities": []}'::jsonb NOT NULL,
    language character varying(16),
    "languageOfferAnswered" boolean DEFAULT false NOT NULL,
    dashboard jsonb DEFAULT '{"activityView": true}'::jsonb NOT NULL
);


--
-- Name: virtual_assistant; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.virtual_assistant (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp without time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp without time zone DEFAULT now() NOT NULL,
    version integer DEFAULT 1 NOT NULL,
    "capabilityGrant" jsonb DEFAULT '[]'::jsonb NOT NULL
);


--
-- Name: virtual_contributor; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.virtual_contributor (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "rowId" integer NOT NULL,
    settings jsonb NOT NULL,
    "platformSettings" jsonb NOT NULL,
    "aiPersonaID" uuid NOT NULL,
    "bodyOfKnowledgeID" character varying(128),
    "promptGraphDefinition" jsonb,
    "listedInStore" boolean NOT NULL,
    "searchVisibility" character varying(128) NOT NULL,
    "dataAccessMode" character varying(128) NOT NULL,
    "interactionModes" text NOT NULL,
    "bodyOfKnowledgeType" character varying(128) NOT NULL,
    "bodyOfKnowledgeDescription" text,
    "accountId" uuid,
    "knowledgeBaseId" uuid
);


--
-- Name: virtual_contributor_rowId_seq; Type: SEQUENCE; Schema: public; Owner: -
--

CREATE SEQUENCE public."virtual_contributor_rowId_seq"
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;


--
-- Name: virtual_contributor_rowId_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: -
--

ALTER SEQUENCE public."virtual_contributor_rowId_seq" OWNED BY public.virtual_contributor."rowId";


--
-- Name: visual; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.visual (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    name character varying NOT NULL,
    uri character varying(2048) NOT NULL,
    "minWidth" integer NOT NULL,
    "maxWidth" integer NOT NULL,
    "minHeight" integer NOT NULL,
    "maxHeight" integer NOT NULL,
    "aspectRatio" numeric(3,1) NOT NULL,
    "allowedTypes" text NOT NULL,
    "alternativeText" character varying(120),
    "authorizationId" uuid,
    "profileId" uuid,
    "mediaGalleryId" uuid,
    "sortOrder" integer
);


--
-- Name: whiteboard; Type: TABLE; Schema: public; Owner: -
--

CREATE TABLE public.whiteboard (
    id uuid DEFAULT public.uuid_generate_v4() NOT NULL,
    "createdDate" timestamp with time zone DEFAULT now() NOT NULL,
    "updatedDate" timestamp with time zone DEFAULT now() NOT NULL,
    version integer NOT NULL,
    "nameID" character varying(36) NOT NULL,
    content text DEFAULT ''::text NOT NULL,
    "createdBy" uuid,
    "contentUpdatePolicy" character varying(128) NOT NULL,
    "previewSettings" jsonb NOT NULL,
    "authorizationId" uuid,
    "profileId" uuid,
    "contentPointer" character varying(512),
    "contentVersion" integer,
    migrated boolean DEFAULT true NOT NULL,
    "draftExpiresAt" timestamp with time zone
);


--
-- Name: activity rowId; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.activity ALTER COLUMN "rowId" SET DEFAULT nextval('public."activity_rowId_seq"'::regclass);


--
-- Name: callout_form_response rowId; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_form_response ALTER COLUMN "rowId" SET DEFAULT nextval('public."callout_form_response_rowId_seq"'::regclass);


--
-- Name: in_app_notification rowId; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.in_app_notification ALTER COLUMN "rowId" SET DEFAULT nextval('public."in_app_notification_rowId_seq"'::regclass);


--
-- Name: innovation_pack rowId; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_pack ALTER COLUMN "rowId" SET DEFAULT nextval('public."innovation_pack_rowId_seq"'::regclass);


--
-- Name: migrations_typeorm id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.migrations_typeorm ALTER COLUMN id SET DEFAULT nextval('public.migrations_typeorm_id_seq'::regclass);


--
-- Name: organization rowId; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organization ALTER COLUMN "rowId" SET DEFAULT nextval('public."organization_rowId_seq"'::regclass);


--
-- Name: platform_audit_entry rowId; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform_audit_entry ALTER COLUMN "rowId" SET DEFAULT nextval('public."platform_audit_entry_rowId_seq"'::regclass);


--
-- Name: query-result-cache id; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public."query-result-cache" ALTER COLUMN id SET DEFAULT nextval('public."query-result-cache_id_seq"'::regclass);


--
-- Name: space rowId; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space ALTER COLUMN "rowId" SET DEFAULT nextval('public."space_rowId_seq"'::regclass);


--
-- Name: template rowId; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template ALTER COLUMN "rowId" SET DEFAULT nextval('public."template_rowId_seq"'::regclass);


--
-- Name: template_content_space rowId; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template_content_space ALTER COLUMN "rowId" SET DEFAULT nextval('public."template_content_space_rowId_seq"'::regclass);


--
-- Name: user rowId; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public."user" ALTER COLUMN "rowId" SET DEFAULT nextval('public."user_rowId_seq"'::regclass);


--
-- Name: virtual_contributor rowId; Type: DEFAULT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.virtual_contributor ALTER COLUMN "rowId" SET DEFAULT nextval('public."virtual_contributor_rowId_seq"'::regclass);


--
-- Name: user_settings PK_00f004f5922a0744d174530d639; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_settings
    ADD CONSTRAINT "PK_00f004f5922a0744d174530d639" PRIMARY KEY (id);


--
-- Name: reference PK_01bacbbdd90839b7dce352e4250; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.reference
    ADD CONSTRAINT "PK_01bacbbdd90839b7dce352e4250" PRIMARY KEY (id);


--
-- Name: tagset PK_01dda0b4883d2ef450ef898038f; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tagset
    ADD CONSTRAINT "PK_01dda0b4883d2ef450ef898038f" PRIMARY KEY (id);


--
-- Name: poll PK_03b5cf19a7f562b231c3458527e; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.poll
    ADD CONSTRAINT "PK_03b5cf19a7f562b231c3458527e" PRIMARY KEY (id);


--
-- Name: organization_verification PK_0557bbac7f6a2f74fccd0791f82; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organization_verification
    ADD CONSTRAINT "PK_0557bbac7f6a2f74fccd0791f82" PRIMARY KEY (id);


--
-- Name: space PK_094f5ec727fe052956a11623640; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space
    ADD CONSTRAINT "PK_094f5ec727fe052956a11623640" PRIMARY KEY (id);


--
-- Name: callout_contribution PK_134f3f38768fa3d01823391e991; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_contribution
    ADD CONSTRAINT "PK_134f3f38768fa3d01823391e991" PRIMARY KEY (id);


--
-- Name: template_content_space PK_140eda2764b73f51493b4ccadc5; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template_content_space
    ADD CONSTRAINT "PK_140eda2764b73f51493b4ccadc5" PRIMARY KEY (id);


--
-- Name: collaboration PK_16651fd53e1fc690513e3346063; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collaboration
    ADD CONSTRAINT "PK_16651fd53e1fc690513e3346063" PRIMARY KEY (id);


--
-- Name: calendar_event PK_176fe24e6eb48c3fef696c7641f; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.calendar_event
    ADD CONSTRAINT "PK_176fe24e6eb48c3fef696c7641f" PRIMARY KEY (id);


--
-- Name: knowledge_base PK_19d3f52f6da1501b7e235f1da5c; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.knowledge_base
    ADD CONSTRAINT "PK_19d3f52f6da1501b7e235f1da5c" PRIMARY KEY (id);


--
-- Name: classification PK_1dc9176492b73104aa3d19ccff4; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.classification
    ADD CONSTRAINT "PK_1dc9176492b73104aa3d19ccff4" PRIMARY KEY (id);


--
-- Name: space_about PK_1e4422476ffe629a206c0d9c3c6; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space_about
    ADD CONSTRAINT "PK_1e4422476ffe629a206c0d9c3c6" PRIMARY KEY (id);


--
-- Name: activity PK_24625a1d6b1b089c8ae206fe467; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.activity
    ADD CONSTRAINT "PK_24625a1d6b1b089c8ae206fe467" PRIMARY KEY (id);


--
-- Name: calendar PK_2492fb846a48ea16d53864e3267; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.calendar
    ADD CONSTRAINT "PK_2492fb846a48ea16d53864e3267" PRIMARY KEY (id);


--
-- Name: link PK_26206fb7186da72fbb9eaa3fac9; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.link
    ADD CONSTRAINT "PK_26206fb7186da72fbb9eaa3fac9" PRIMARY KEY (id);


--
-- Name: tagset_template_set PK_2836cef181f1d38f8ecbe9de246; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tagset_template_set
    ADD CONSTRAINT "PK_2836cef181f1d38f8ecbe9de246" PRIMARY KEY (id);


--
-- Name: communication PK_392407b9e9100bee1a64e26cd5d; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.communication
    ADD CONSTRAINT "PK_392407b9e9100bee1a64e26cd5d" PRIMARY KEY (id);


--
-- Name: credential PK_3a5169bcd3d5463cefeec78be82; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.credential
    ADD CONSTRAINT "PK_3a5169bcd3d5463cefeec78be82" PRIMARY KEY (id);


--
-- Name: library PK_3a61ae2e897d9b5a59a64e91aa4; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.library
    ADD CONSTRAINT "PK_3a61ae2e897d9b5a59a64e91aa4" PRIMARY KEY (id);


--
-- Name: user_group PK_3c29fba6fe013ec8724378ce7c9; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_group
    ADD CONSTRAINT "PK_3c29fba6fe013ec8724378ce7c9" PRIMARY KEY (id);


--
-- Name: profile PK_3dd8bfc97e4a77c70971591bdcb; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.profile
    ADD CONSTRAINT "PK_3dd8bfc97e4a77c70971591bdcb" PRIMARY KEY (id);


--
-- Name: organization PK_472c1f99a32def1b0abb219cd67; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organization
    ADD CONSTRAINT "PK_472c1f99a32def1b0abb219cd67" PRIMARY KEY (id);


--
-- Name: migrations_typeorm PK_48f349806db3f6cc916da893c67; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.migrations_typeorm
    ADD CONSTRAINT "PK_48f349806db3f6cc916da893c67" PRIMARY KEY (id);


--
-- Name: ai_server PK_4cc0c8ee45be0f83651f174f4c6; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ai_server
    ADD CONSTRAINT "PK_4cc0c8ee45be0f83651f174f4c6" PRIMARY KEY (id);


--
-- Name: account PK_54115ee388cdb6d86bb4bf5b2ea; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.account
    ADD CONSTRAINT "PK_54115ee388cdb6d86bb4bf5b2ea" PRIMARY KEY (id);


--
-- Name: application PK_569e0c3e863ebdf5f2408ee1670; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.application
    ADD CONSTRAINT "PK_569e0c3e863ebdf5f2408ee1670" PRIMARY KEY (id);


--
-- Name: poll_option PK_5fdd46d449ddcc8201aed9b5a1b; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.poll_option
    ADD CONSTRAINT "PK_5fdd46d449ddcc8201aed9b5a1b" PRIMARY KEY (id);


--
-- Name: memo PK_612b46ac33a01fda3efb085302d; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.memo
    ADD CONSTRAINT "PK_612b46ac33a01fda3efb085302d" PRIMARY KEY (id);


--
-- Name: license_plan PK_634fff4dbc0551f321cbc687725; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.license_plan
    ADD CONSTRAINT "PK_634fff4dbc0551f321cbc687725" PRIMARY KEY (id);


--
-- Name: storage_aggregator PK_66372534c4528a713d60c28284d; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_aggregator
    ADD CONSTRAINT "PK_66372534c4528a713d60c28284d" PRIMARY KEY (id);


--
-- Name: platform_invitation PK_66d9303d58aa97cdf0a9a3896f8; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform_invitation
    ADD CONSTRAINT "PK_66d9303d58aa97cdf0a9a3896f8" PRIMARY KEY (id);


--
-- Name: role_set PK_68be1f1c57124a17e621febc139; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.role_set
    ADD CONSTRAINT "PK_68be1f1c57124a17e621febc139" PRIMARY KEY (id);


--
-- Name: query-result-cache PK_6a98f758d8bfd010e7e10ffd3d3; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public."query-result-cache"
    ADD CONSTRAINT "PK_6a98f758d8bfd010e7e10ffd3d3" PRIMARY KEY (id);


--
-- Name: innovation_hub PK_763015ae2feecc8aecbc2ec991d; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_hub
    ADD CONSTRAINT "PK_763015ae2feecc8aecbc2ec991d" PRIMARY KEY (id);


--
-- Name: license_entitlement PK_7666dbb50926db5ed4b12658684; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.license_entitlement
    ADD CONSTRAINT "PK_7666dbb50926db5ed4b12658684" PRIMARY KEY (id);


--
-- Name: innovation_pack PK_7a2377a54df86416c58289a3efe; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_pack
    ADD CONSTRAINT "PK_7a2377a54df86416c58289a3efe" PRIMARY KEY (id);


--
-- Name: lifecycle PK_7c4838795fe07c9031abb6762f7; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.lifecycle
    ADD CONSTRAINT "PK_7c4838795fe07c9031abb6762f7" PRIMARY KEY (id);


--
-- Name: licensing_framework PK_835def882f9474bb983040198ef; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.licensing_framework
    ADD CONSTRAINT "PK_835def882f9474bb983040198ef" PRIMARY KEY (id);


--
-- Name: templates_manager PK_83750198647c82e3586eda4cb37; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.templates_manager
    ADD CONSTRAINT "PK_83750198647c82e3586eda4cb37" PRIMARY KEY (id);


--
-- Name: conversation PK_864528ec4274360a40f66c29845; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.conversation
    ADD CONSTRAINT "PK_864528ec4274360a40f66c29845" PRIMARY KEY (id);


--
-- Name: location PK_876d7bdba03c72251ec4c2dc827; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.location
    ADD CONSTRAINT "PK_876d7bdba03c72251ec4c2dc827" PRIMARY KEY (id);


--
-- Name: application_questions PK_8ad19e3509fc72da4aefa39891f; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.application_questions
    ADD CONSTRAINT "PK_8ad19e3509fc72da4aefa39891f" PRIMARY KEY ("applicationId", "nvpId");


--
-- Name: form PK_8f72b95aa2f8ba82cf95dc7579e; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.form
    ADD CONSTRAINT "PK_8f72b95aa2f8ba82cf95dc7579e" PRIMARY KEY (id);


--
-- Name: tagset_template PK_92ce1dc09c60bf1e11f040133b2; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tagset_template
    ADD CONSTRAINT "PK_92ce1dc09c60bf1e11f040133b2" PRIMARY KEY (id);


--
-- Name: storage_bucket PK_97cd0c3fe7f51e34216822e5f91; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_bucket
    ADD CONSTRAINT "PK_97cd0c3fe7f51e34216822e5f91" PRIMARY KEY (id);


--
-- Name: in_app_notification PK_9c57597f8e042ab80df73847de4; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.in_app_notification
    ADD CONSTRAINT "PK_9c57597f8e042ab80df73847de4" PRIMARY KEY (id);


--
-- Name: callout_framing PK_9d2f7f4f0fad68294a364bc2071; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_framing
    ADD CONSTRAINT "PK_9d2f7f4f0fad68294a364bc2071" PRIMARY KEY (id);


--
-- Name: whiteboard PK_a699ea2431d3243458dc9350c0a; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.whiteboard
    ADD CONSTRAINT "PK_a699ea2431d3243458dc9350c0a" PRIMARY KEY (id);


--
-- Name: ai_persona PK_a6d9eb6a9c43c5d07d358ed2e2a; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ai_persona
    ADD CONSTRAINT "PK_a6d9eb6a9c43c5d07d358ed2e2a" PRIMARY KEY (id);


--
-- Name: actor PK_actor_id; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.actor
    ADD CONSTRAINT "PK_actor_id" PRIMARY KEY (id);


--
-- Name: visual PK_af8132b2ef744e2703ea70799cc; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.visual
    ADD CONSTRAINT "PK_af8132b2ef744e2703ea70799cc" PRIMARY KEY (id);


--
-- Name: messaging PK_afd123d5f76102a40cb74d9e5bf; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.messaging
    ADD CONSTRAINT "PK_afd123d5f76102a40cb74d9e5bf" PRIMARY KEY (id);


--
-- Name: callout PK_b0de4e3682528ac95da8263cfea; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout
    ADD CONSTRAINT "PK_b0de4e3682528ac95da8263cfea" PRIMARY KEY (id);


--
-- Name: media_gallery PK_b17b5c7f5529796539b566d6506; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.media_gallery
    ADD CONSTRAINT "PK_b17b5c7f5529796539b566d6506" PRIMARY KEY (id);


--
-- Name: role PK_b36bcfe02fc8de3c57a8b2391c2; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.role
    ADD CONSTRAINT "PK_b36bcfe02fc8de3c57a8b2391c2" PRIMARY KEY (id);


--
-- Name: virtual_contributor PK_b81a1ab0eb4d1a0dfeec54faf0b; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.virtual_contributor
    ADD CONSTRAINT "PK_b81a1ab0eb4d1a0dfeec54faf0b" PRIMARY KEY (id);


--
-- Name: discussion PK_b93169eb129e530c6a4c3b9fda1; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.discussion
    ADD CONSTRAINT "PK_b93169eb129e530c6a4c3b9fda1" PRIMARY KEY (id);


--
-- Name: template_default PK_bd6d9c154d91399a10665131daa; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template_default
    ADD CONSTRAINT "PK_bd6d9c154d91399a10665131daa" PRIMARY KEY (id);


--
-- Name: post PK_be5fda3aac270b134ff9c21cdee; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.post
    ADD CONSTRAINT "PK_be5fda3aac270b134ff9c21cdee" PRIMARY KEY (id);


--
-- Name: invitation PK_beb994737756c0f18a1c1f8669c; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invitation
    ADD CONSTRAINT "PK_beb994737756c0f18a1c1f8669c" PRIMARY KEY (id);


--
-- Name: platform PK_c33d6abeebd214bd2850bfd6b8e; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform
    ADD CONSTRAINT "PK_c33d6abeebd214bd2850bfd6b8e" PRIMARY KEY (id);


--
-- Name: collabora_document PK_c3f8d423d641ce7fa09b047212e; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collabora_document
    ADD CONSTRAINT "PK_c3f8d423d641ce7fa09b047212e" PRIMARY KEY (id);


--
-- Name: room PK_c6d46db005d623e691b2fbcba23; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.room
    ADD CONSTRAINT "PK_c6d46db005d623e691b2fbcba23" PRIMARY KEY (id);


--
-- Name: user PK_cace4a159ff9f2512dd42373760; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public."user"
    ADD CONSTRAINT "PK_cace4a159ff9f2512dd42373760" PRIMARY KEY (id);


--
-- Name: community PK_cae794115a383328e8923de4193; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.community
    ADD CONSTRAINT "PK_cae794115a383328e8923de4193" PRIMARY KEY (id);


--
-- Name: innovation_flow_state PK_cf4cf4b35e0102b2289afd4f671; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_flow_state
    ADD CONSTRAINT "PK_cf4cf4b35e0102b2289afd4f671" PRIMARY KEY (id);


--
-- Name: classification_entry PK_classification_entry_id; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.classification_entry
    ADD CONSTRAINT "PK_classification_entry_id" PRIMARY KEY (id);


--
-- Name: conversation_membership PK_conversation_membership_conv_actor; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.conversation_membership
    ADD CONSTRAINT "PK_conversation_membership_conv_actor" PRIMARY KEY ("conversationId", "actorId");


--
-- Name: templates_set PK_db6605bb92461e7876fd9ec1856; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.templates_set
    ADD CONSTRAINT "PK_db6605bb92461e7876fd9ec1856" PRIMARY KEY (id);


--
-- Name: innovation_flow PK_de1265f614a1c80469975d0aabf; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_flow
    ADD CONSTRAINT "PK_de1265f614a1c80469975d0aabf" PRIMARY KEY (id);


--
-- Name: file PK_e57d3357f83f3cdc0acffc3d777; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.file
    ADD CONSTRAINT "PK_e57d3357f83f3cdc0acffc3d777" PRIMARY KEY (id);


--
-- Name: callout_contribution_defaults PK_e849012977f1f9f3b788ca38100; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_contribution_defaults
    ADD CONSTRAINT "PK_e849012977f1f9f3b788ca38100" PRIMARY KEY (id);


--
-- Name: callouts_set PK_ea25b817d864ffa7e41a9254749; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callouts_set
    ADD CONSTRAINT "PK_ea25b817d864ffa7e41a9254749" PRIMARY KEY (id);


--
-- Name: license_policy PK_ed04907056b7979aeb579ddb77f; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.license_policy
    ADD CONSTRAINT "PK_ed04907056b7979aeb579ddb77f" PRIMARY KEY (id);


--
-- Name: license PK_f168ac1ca5ba87286d03b2ef905; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.license
    ADD CONSTRAINT "PK_f168ac1ca5ba87286d03b2ef905" PRIMARY KEY (id);


--
-- Name: nvp PK_f5bf73eba4f373433cb9bb75e88; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.nvp
    ADD CONSTRAINT "PK_f5bf73eba4f373433cb9bb75e88" PRIMARY KEY (id);


--
-- Name: timeline PK_f841188896cefd9277904ec40b9; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.timeline
    ADD CONSTRAINT "PK_f841188896cefd9277904ec40b9" PRIMARY KEY (id);


--
-- Name: callout_form_response PK_f9c98692bcf0b93b84c65963667; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_form_response
    ADD CONSTRAINT "PK_f9c98692bcf0b93b84c65963667" PRIMARY KEY (id);


--
-- Name: template PK_fbae2ac36bd9b5e1e793b957b7f; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template
    ADD CONSTRAINT "PK_fbae2ac36bd9b5e1e793b957b7f" PRIMARY KEY (id);


--
-- Name: poll_vote PK_fd002d371201c472490ba89c6a0; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.poll_vote
    ADD CONSTRAINT "PK_fd002d371201c472490ba89c6a0" PRIMARY KEY (id);


--
-- Name: authorization_policy PK_fe66e152ac920baa9a53a3499b7; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.authorization_policy
    ADD CONSTRAINT "PK_fe66e152ac920baa9a53a3499b7" PRIMARY KEY (id);


--
-- Name: community_guidelines PK_ffbea98bc7b27d7b72e5f1d2de8; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.community_guidelines
    ADD CONSTRAINT "PK_ffbea98bc7b27d7b72e5f1d2de8" PRIMARY KEY (id);


--
-- Name: callout_form PK_ffc4704bfd30735a95ffa6bb3cd; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_form
    ADD CONSTRAINT "PK_ffc4704bfd30735a95ffa6bb3cd" PRIMARY KEY (id);


--
-- Name: forum PK_ffd925a9b1fa44ab1ce26c9821c; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.forum
    ADD CONSTRAINT "PK_ffd925a9b1fa44ab1ce26c9821c" PRIMARY KEY (id);


--
-- Name: mcp_api_key PK_mcp_api_key_id; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.mcp_api_key
    ADD CONSTRAINT "PK_mcp_api_key_id" PRIMARY KEY (id);


--
-- Name: platform_audit_entry PK_platform_audit_entry_id; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform_audit_entry
    ADD CONSTRAINT "PK_platform_audit_entry_id" PRIMARY KEY (id);


--
-- Name: push_subscription PK_push_subscription; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.push_subscription
    ADD CONSTRAINT "PK_push_subscription" PRIMARY KEY (id);


--
-- Name: reaction PK_reaction; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.reaction
    ADD CONSTRAINT "PK_reaction" PRIMARY KEY (id);


--
-- Name: signing_attempt PK_signing_attempt; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.signing_attempt
    ADD CONSTRAINT "PK_signing_attempt" PRIMARY KEY (id);


--
-- Name: virtual_assistant PK_virtual_assistant_id; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.virtual_assistant
    ADD CONSTRAINT "PK_virtual_assistant_id" PRIMARY KEY (id);


--
-- Name: role_set REL_00905b142498f63e76d38fb254; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.role_set
    ADD CONSTRAINT "REL_00905b142498f63e76d38fb254" UNIQUE ("applicationFormId");


--
-- Name: post REL_042b9825d770d6b3009ae206c2; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.post
    ADD CONSTRAINT "REL_042b9825d770d6b3009ae206c2" UNIQUE ("commentsId");


--
-- Name: storage_aggregator REL_0647707288c243e60091c8d862; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_aggregator
    ADD CONSTRAINT "REL_0647707288c243e60091c8d862" UNIQUE ("directStorageId");


--
-- Name: callout REL_0674c137336c2417df036053b6; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout
    ADD CONSTRAINT "REL_0674c137336c2417df036053b6" UNIQUE ("classificationId");


--
-- Name: link REL_07f249ac87502495710a62c5c0; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.link
    ADD CONSTRAINT "REL_07f249ac87502495710a62c5c0" UNIQUE ("authorizationId");


--
-- Name: knowledge_base REL_0e8a8e02916c701eeed6bf866a; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.knowledge_base
    ADD CONSTRAINT "REL_0e8a8e02916c701eeed6bf866a" UNIQUE ("profileId");


--
-- Name: poll REL_0f5c276b165d753be456719497; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.poll
    ADD CONSTRAINT "REL_0f5c276b165d753be456719497" UNIQUE ("authorizationId");


--
-- Name: user REL_10458c50c10436b6d589b40e5c; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public."user"
    ADD CONSTRAINT "REL_10458c50c10436b6d589b40e5c" UNIQUE ("storageAggregatorId");


--
-- Name: template_content_space REL_1101883dd80b6c54f3171979b9; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template_content_space
    ADD CONSTRAINT "REL_1101883dd80b6c54f3171979b9" UNIQUE ("collaborationId");


--
-- Name: collabora_document REL_180cd4e73943f2eb8016fd7c71; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collabora_document
    ADD CONSTRAINT "REL_180cd4e73943f2eb8016fd7c71" UNIQUE ("profileId");


--
-- Name: templates_manager REL_19ea19263c6016f411fb008243; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.templates_manager
    ADD CONSTRAINT "REL_19ea19263c6016f411fb008243" UNIQUE ("authorizationId");


--
-- Name: organization_verification REL_1cc3b275fc2a9d9d9b0ae33b31; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organization_verification
    ADD CONSTRAINT "REL_1cc3b275fc2a9d9d9b0ae33b31" UNIQUE ("lifecycleId");


--
-- Name: callouts_set REL_211515f7e21e93136a6b905e84; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callouts_set
    ADD CONSTRAINT "REL_211515f7e21e93136a6b905e84" UNIQUE ("tagsetTemplateSetId");


--
-- Name: license_policy REL_23d4d78ea8db637df031f86f03; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.license_policy
    ADD CONSTRAINT "REL_23d4d78ea8db637df031f86f03" UNIQUE ("authorizationId");


--
-- Name: collaboration REL_262ecf3f5d70b82a4833618425; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collaboration
    ADD CONSTRAINT "REL_262ecf3f5d70b82a4833618425" UNIQUE ("authorizationId");


--
-- Name: ai_persona REL_293f0d3ef60cb0ca0006044ecf; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ai_persona
    ADD CONSTRAINT "REL_293f0d3ef60cb0ca0006044ecf" UNIQUE ("authorizationId");


--
-- Name: licensing_framework REL_29b5cd2c555b47f80942dfa4aa; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.licensing_framework
    ADD CONSTRAINT "REL_29b5cd2c555b47f80942dfa4aa" UNIQUE ("authorizationId");


--
-- Name: discussion REL_2d8a3ca181c3f0346817685d21; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.discussion
    ADD CONSTRAINT "REL_2d8a3ca181c3f0346817685d21" UNIQUE ("profileId");


--
-- Name: user_settings REL_320cf6b7374f1204df6741bbb0; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_settings
    ADD CONSTRAINT "REL_320cf6b7374f1204df6741bbb0" UNIQUE ("authorizationId");


--
-- Name: callout_form REL_321286ea3f8efe406a41b70c9b; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_form
    ADD CONSTRAINT "REL_321286ea3f8efe406a41b70c9b" UNIQUE ("framingId");


--
-- Name: space_about REL_35584de03c66d9d473cbbe9d37; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space_about
    ADD CONSTRAINT "REL_35584de03c66d9d473cbbe9d37" UNIQUE ("profileId");


--
-- Name: collaboration REL_35c6b1de6d4d89dfe8e9c85d77; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collaboration
    ADD CONSTRAINT "REL_35c6b1de6d4d89dfe8e9c85d77" UNIQUE ("innovationFlowId");


--
-- Name: callout REL_36b0da55acff774d0845aeb55f; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout
    ADD CONSTRAINT "REL_36b0da55acff774d0845aeb55f" UNIQUE ("contributionDefaultsId");


--
-- Name: innovation_hub REL_36c8905c2c6c59467c60d94fd8; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_hub
    ADD CONSTRAINT "REL_36c8905c2c6c59467c60d94fd8" UNIQUE ("profileId");


--
-- Name: platform REL_36d8347a558f81ced8a621fe50; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform
    ADD CONSTRAINT "REL_36d8347a558f81ced8a621fe50" UNIQUE ("licensingFrameworkId");


--
-- Name: library REL_3879db652f2421337691219ace; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.library
    ADD CONSTRAINT "REL_3879db652f2421337691219ace" UNIQUE ("authorizationId");


--
-- Name: post REL_390343b22abec869bf80041933; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.post
    ADD CONSTRAINT "REL_390343b22abec869bf80041933" UNIQUE ("authorizationId");


--
-- Name: user REL_390395c3d8592e3e8d8422ce85; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public."user"
    ADD CONSTRAINT "REL_390395c3d8592e3e8d8422ce85" UNIQUE ("settingsId");


--
-- Name: organization REL_395aa74996a1f978b4969d114b; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organization
    ADD CONSTRAINT "REL_395aa74996a1f978b4969d114b" UNIQUE ("storageAggregatorId");


--
-- Name: forum REL_3b0c92945f36d06f37de80285d; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.forum
    ADD CONSTRAINT "REL_3b0c92945f36d06f37de80285d" UNIQUE ("authorizationId");


--
-- Name: community REL_3b8f390d76263ef5996869da07; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.community
    ADD CONSTRAINT "REL_3b8f390d76263ef5996869da07" UNIQUE ("roleSetId");


--
-- Name: link REL_3bfc8c1aaec1395cc148268d3c; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.link
    ADD CONSTRAINT "REL_3bfc8c1aaec1395cc148268d3c" UNIQUE ("profileId");


--
-- Name: community_guidelines REL_3d60fe4fa40d54bad7d51bb4bd; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.community_guidelines
    ADD CONSTRAINT "REL_3d60fe4fa40d54bad7d51bb4bd" UNIQUE ("profileId");


--
-- Name: memo REL_3eae185405c8e3a7d1828cf863; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.memo
    ADD CONSTRAINT "REL_3eae185405c8e3a7d1828cf863" UNIQUE ("profileId");


--
-- Name: space REL_3ef80ef55ba1a1d45e625ea838; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space
    ADD CONSTRAINT "REL_3ef80ef55ba1a1d45e625ea838" UNIQUE ("licenseId");


--
-- Name: collabora_document REL_3f8c429460dfb60946fb2ea697; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collabora_document
    ADD CONSTRAINT "REL_3f8c429460dfb60946fb2ea697" UNIQUE ("authorizationId");


--
-- Name: whiteboard REL_3f9e9e2798d2a4d84b16ee8477; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.whiteboard
    ADD CONSTRAINT "REL_3f9e9e2798d2a4d84b16ee8477" UNIQUE ("profileId");


--
-- Name: virtual_contributor REL_409cc6ee5429588f868cd59a1d; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.virtual_contributor
    ADD CONSTRAINT "REL_409cc6ee5429588f868cd59a1d" UNIQUE ("knowledgeBaseId");


--
-- Name: platform REL_40f3ebb0c2a0b2a1557e67f849; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform
    ADD CONSTRAINT "REL_40f3ebb0c2a0b2a1557e67f849" UNIQUE ("roleSetId");


--
-- Name: classification REL_42422fc4b9dfe4424046f12d8f; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.classification
    ADD CONSTRAINT "REL_42422fc4b9dfe4424046f12d8f" UNIQUE ("authorizationId");


--
-- Name: licensing_framework REL_427ff5dfcabbc692ed6d71acae; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.licensing_framework
    ADD CONSTRAINT "REL_427ff5dfcabbc692ed6d71acae" UNIQUE ("licensePolicyId");


--
-- Name: template REL_4318f97beabd362a8a09e9d320; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template
    ADD CONSTRAINT "REL_4318f97beabd362a8a09e9d320" UNIQUE ("authorizationId");


--
-- Name: profile REL_432056041df0e4337b17ff7b09; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.profile
    ADD CONSTRAINT "REL_432056041df0e4337b17ff7b09" UNIQUE ("locationId");


--
-- Name: discussion REL_4555dccdda9ba57d8e3a634cd0; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.discussion
    ADD CONSTRAINT "REL_4555dccdda9ba57d8e3a634cd0" UNIQUE ("authorizationId");


--
-- Name: callout_framing REL_471fa4cb18d52aafe50e51dfe1; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_framing
    ADD CONSTRAINT "REL_471fa4cb18d52aafe50e51dfe1" UNIQUE ("mediaGalleryId");


--
-- Name: profile REL_4a1c74fd2a61b32d9d9500e065; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.profile
    ADD CONSTRAINT "REL_4a1c74fd2a61b32d9d9500e065" UNIQUE ("storageBucketId");


--
-- Name: visual REL_4fbd109f9bb84f58b7a3c60649; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.visual
    ADD CONSTRAINT "REL_4fbd109f9bb84f58b7a3c60649" UNIQUE ("authorizationId");


--
-- Name: discussion REL_5337074c9b818bb63e6f314c80; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.discussion
    ADD CONSTRAINT "REL_5337074c9b818bb63e6f314c80" UNIQUE ("commentsId");


--
-- Name: timeline REL_56aae15a664b2889a1a11c2cf8; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.timeline
    ADD CONSTRAINT "REL_56aae15a664b2889a1a11c2cf8" UNIQUE ("calendarId");


--
-- Name: application REL_56f5614fff0028d40370499582; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.application
    ADD CONSTRAINT "REL_56f5614fff0028d40370499582" UNIQUE ("authorizationId");


--
-- Name: messaging REL_57e3ee47af26b479a67e7f94da; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.messaging
    ADD CONSTRAINT "REL_57e3ee47af26b479a67e7f94da" UNIQUE ("authorizationId");


--
-- Name: organization REL_5a72d5b37312bac2e0a0115718; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organization
    ADD CONSTRAINT "REL_5a72d5b37312bac2e0a0115718" UNIQUE ("verificationId");


--
-- Name: callout_contribution REL_5e34f9a356f6254b8da24f8947; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_contribution
    ADD CONSTRAINT "REL_5e34f9a356f6254b8da24f8947" UNIQUE ("whiteboardId");


--
-- Name: innovation_pack REL_5facd6d188068a5a1c5b6f07fc; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_pack
    ADD CONSTRAINT "REL_5facd6d188068a5a1c5b6f07fc" UNIQUE ("profileId");


--
-- Name: timeline REL_5fe58ece01b48496aebc04733d; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.timeline
    ADD CONSTRAINT "REL_5fe58ece01b48496aebc04733d" UNIQUE ("authorizationId");


--
-- Name: knowledge_base REL_610fe23f4b0c4d8e38f0d0fbf3; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.knowledge_base
    ADD CONSTRAINT "REL_610fe23f4b0c4d8e38f0d0fbf3" UNIQUE ("authorizationId");


--
-- Name: callout REL_6289dee12effb51320051c6f1f; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout
    ADD CONSTRAINT "REL_6289dee12effb51320051c6f1f" UNIQUE ("authorizationId");


--
-- Name: callout REL_62ed316cda7b75735b20307b47; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout
    ADD CONSTRAINT "REL_62ed316cda7b75735b20307b47" UNIQUE ("commentsId");


--
-- Name: community_guidelines REL_684b272e6f7459439d41d2879e; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.community_guidelines
    ADD CONSTRAINT "REL_684b272e6f7459439d41d2879e" UNIQUE ("authorizationId");


--
-- Name: space REL_68fa2c2b00cc1ed77e7c225e8b; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space
    ADD CONSTRAINT "REL_68fa2c2b00cc1ed77e7c225e8b" UNIQUE ("communityId");


--
-- Name: template_content_space REL_6c3991ba75f25e07d478a6296d; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template_content_space
    ADD CONSTRAINT "REL_6c3991ba75f25e07d478a6296d" UNIQUE ("authorizationId");


--
-- Name: calendar REL_6e74d59afda096b68d12a69969; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.calendar
    ADD CONSTRAINT "REL_6e74d59afda096b68d12a69969" UNIQUE ("authorizationId");


--
-- Name: community REL_6e7584bfb417bd0f8e8696ab58; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.community
    ADD CONSTRAINT "REL_6e7584bfb417bd0f8e8696ab58" UNIQUE ("authorizationId");


--
-- Name: reference REL_73e8ae665a49366ca7e2866a45; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.reference
    ADD CONSTRAINT "REL_73e8ae665a49366ca7e2866a45" UNIQUE ("authorizationId");


--
-- Name: templates_manager REL_7ba875eee72ec5fcbe2355124d; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.templates_manager
    ADD CONSTRAINT "REL_7ba875eee72ec5fcbe2355124d" UNIQUE ("templatesSetId");


--
-- Name: callout_framing REL_7c71c36a3eba63b8b52b30eb25; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_framing
    ADD CONSTRAINT "REL_7c71c36a3eba63b8b52b30eb25" UNIQUE ("memoId");


--
-- Name: application REL_7ec2857c7d8d16432ffca1cb3d; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.application
    ADD CONSTRAINT "REL_7ec2857c7d8d16432ffca1cb3d" UNIQUE ("lifecycleId");


--
-- Name: community REL_7fbe50fa78a37776ad962cb764; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.community
    ADD CONSTRAINT "REL_7fbe50fa78a37776ad962cb764" UNIQUE ("communicationId");


--
-- Name: platform REL_81f92b22d30540102e9654e892; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform
    ADD CONSTRAINT "REL_81f92b22d30540102e9654e892" UNIQUE ("templatesManagerId");


--
-- Name: space_about REL_830c5cd4eda4b4ba8e297101c7; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space_about
    ADD CONSTRAINT "REL_830c5cd4eda4b4ba8e297101c7" UNIQUE ("guidelinesId");


--
-- Name: account REL_8339e62882f239dc00ff5866f8; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.account
    ADD CONSTRAINT "REL_8339e62882f239dc00ff5866f8" UNIQUE ("licenseId");


--
-- Name: innovation_flow_state REL_83d9f1d85d3ca51828168ea336; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_flow_state
    ADD CONSTRAINT "REL_83d9f1d85d3ca51828168ea336" UNIQUE ("authorizationId");


--
-- Name: organization REL_857684833bbd26eff72f97bcfd; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organization
    ADD CONSTRAINT "REL_857684833bbd26eff72f97bcfd" UNIQUE ("roleSetId");


--
-- Name: innovation_flow REL_858fd06a671b804765d91251e6; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_flow
    ADD CONSTRAINT "REL_858fd06a671b804765d91251e6" UNIQUE ("flowStatesTagsetTemplateId");


--
-- Name: innovation_pack REL_8af8122897b05315e7eb892525; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_pack
    ADD CONSTRAINT "REL_8af8122897b05315e7eb892525" UNIQUE ("authorizationId");


--
-- Name: callout_framing REL_8bc0e1f40be5816d3a593cbf7f; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_framing
    ADD CONSTRAINT "REL_8bc0e1f40be5816d3a593cbf7f" UNIQUE ("whiteboardId");


--
-- Name: space_about REL_8ce1fdaa7405b062b0102ce5f1; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space_about
    ADD CONSTRAINT "REL_8ce1fdaa7405b062b0102ce5f1" UNIQUE ("authorizationId");


--
-- Name: calendar_event REL_8ee86afa2808a4ab523b9ee6c5; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.calendar_event
    ADD CONSTRAINT "REL_8ee86afa2808a4ab523b9ee6c5" UNIQUE ("authorizationId");


--
-- Name: callouts_set REL_8f3fd7a83451183166aac4ad02; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callouts_set
    ADD CONSTRAINT "REL_8f3fd7a83451183166aac4ad02" UNIQUE ("authorizationId");


--
-- Name: calendar_event REL_9349e137959f3ca5818c2e62b3; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.calendar_event
    ADD CONSTRAINT "REL_9349e137959f3ca5818c2e62b3" UNIQUE ("profileId");


--
-- Name: account REL_950221e932175dc7cf7c006488; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.account
    ADD CONSTRAINT "REL_950221e932175dc7cf7c006488" UNIQUE ("storageAggregatorId");


--
-- Name: innovation_flow REL_96a8cbe1706f459fd7d883be9b; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_flow
    ADD CONSTRAINT "REL_96a8cbe1706f459fd7d883be9b" UNIQUE ("profileId");


--
-- Name: post REL_970844fcd10c2b6df7c1b49eac; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.post
    ADD CONSTRAINT "REL_970844fcd10c2b6df7c1b49eac" UNIQUE ("profileId");


--
-- Name: knowledge_base REL_970b16bb8c1f8daee6135b00c8; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.knowledge_base
    ADD CONSTRAINT "REL_970b16bb8c1f8daee6135b00c8" UNIQUE ("calloutsSetId");


--
-- Name: callout_contribution REL_97fefc97fb254c30577696e1c0; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_contribution
    ADD CONSTRAINT "REL_97fefc97fb254c30577696e1c0" UNIQUE ("postId");


--
-- Name: space REL_980c4643d7d9de1b97bc39f518; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space
    ADD CONSTRAINT "REL_980c4643d7d9de1b97bc39f518" UNIQUE ("storageAggregatorId");


--
-- Name: user_group REL_9912e4cfc1e09848a392a65151; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_group
    ADD CONSTRAINT "REL_9912e4cfc1e09848a392a65151" UNIQUE ("profileId");


--
-- Name: template_content_space REL_9d01f912e7465553e45a551509; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template_content_space
    ADD CONSTRAINT "REL_9d01f912e7465553e45a551509" UNIQUE ("aboutId");


--
-- Name: ai_server REL_9d520fa5fed56042918e48fc4b; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ai_server
    ADD CONSTRAINT "REL_9d520fa5fed56042918e48fc4b" UNIQUE ("authorizationId");


--
-- Name: template_default REL_9dbeb9326140b3ce01c1037efe; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template_default
    ADD CONSTRAINT "REL_9dbeb9326140b3ce01c1037efe" UNIQUE ("authorizationId");


--
-- Name: collaboration REL_9e1ebbc0972fa354d33b67a1a0; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collaboration
    ADD CONSTRAINT "REL_9e1ebbc0972fa354d33b67a1a0" UNIQUE ("calloutsSetId");


--
-- Name: platform REL_9f621c51dd854634d8766a9cfa; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform
    ADD CONSTRAINT "REL_9f621c51dd854634d8766a9cfa" UNIQUE ("authorizationId");


--
-- Name: file REL_9fb9257b14ec21daf5bc9aa4c8; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.file
    ADD CONSTRAINT "REL_9fb9257b14ec21daf5bc9aa4c8" UNIQUE ("tagsetId");


--
-- Name: innovation_pack REL_a1441e46c8d36090e1f6477cea; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_pack
    ADD CONSTRAINT "REL_a1441e46c8d36090e1f6477cea" UNIQUE ("templatesSetId");


--
-- Name: communication REL_a20c5901817dd09d5906537e08; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.communication
    ADD CONSTRAINT "REL_a20c5901817dd09d5906537e08" UNIQUE ("authorizationId");


--
-- Name: conversation REL_a6cdd15ca94945e57a3abbf64d; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.conversation
    ADD CONSTRAINT "REL_a6cdd15ca94945e57a3abbf64d" UNIQUE ("authorizationId");


--
-- Name: innovation_flow REL_a6e050daa4c7a3ab1e411c3651; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_flow
    ADD CONSTRAINT "REL_a6e050daa4c7a3ab1e411c3651" UNIQUE ("authorizationId");


--
-- Name: profile REL_a96475631aba7dce41db03cc8b; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.profile
    ADD CONSTRAINT "REL_a96475631aba7dce41db03cc8b" UNIQUE ("authorizationId");


--
-- Name: collaboration REL_aa5815c9577533141cbc4aebe9; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collaboration
    ADD CONSTRAINT "REL_aa5815c9577533141cbc4aebe9" UNIQUE ("licenseId");


--
-- Name: role_set REL_b038f74c8d4eadb839e78b99ce; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.role_set
    ADD CONSTRAINT "REL_b038f74c8d4eadb839e78b99ce" UNIQUE ("authorizationId");


--
-- Name: invitation REL_b0c80ccf319a1c7a7af12b3998; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invitation
    ADD CONSTRAINT "REL_b0c80ccf319a1c7a7af12b3998" UNIQUE ("lifecycleId");


--
-- Name: invitation REL_b132226941570cb650a4023d49; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invitation
    ADD CONSTRAINT "REL_b132226941570cb650a4023d49" UNIQUE ("authorizationId");


--
-- Name: innovation_hub REL_b411e4f27d77a96eccdabbf4b4; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_hub
    ADD CONSTRAINT "REL_b411e4f27d77a96eccdabbf4b4" UNIQUE ("authorizationId");


--
-- Name: calendar_event REL_b5069b11030e9608ee4468f850; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.calendar_event
    ADD CONSTRAINT "REL_b5069b11030e9608ee4468f850" UNIQUE ("commentsId");


--
-- Name: template_default REL_b6617b64c6ea8ebb24947ddbd4; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template_default
    ADD CONSTRAINT "REL_b6617b64c6ea8ebb24947ddbd4" UNIQUE ("templateId");


--
-- Name: callout_contribution REL_bdf2d0eced5c95968a85caaaae; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_contribution
    ADD CONSTRAINT "REL_bdf2d0eced5c95968a85caaaae" UNIQUE ("linkId");


--
-- Name: license REL_bfd01743815f0dd68ac1c5c45c; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.license
    ADD CONSTRAINT "REL_bfd01743815f0dd68ac1c5c45c" UNIQUE ("authorizationId");


--
-- Name: platform_invitation REL_c0448d2c992a62c9c11bd0f142; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform_invitation
    ADD CONSTRAINT "REL_c0448d2c992a62c9c11bd0f142" UNIQUE ("authorizationId");


--
-- Name: role_set REL_c25bfb0c837427dd54e250b240; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.role_set
    ADD CONSTRAINT "REL_c25bfb0c837427dd54e250b240" UNIQUE ("licenseId");


--
-- Name: memo REL_c3a02e516496db62a676a0bfb7; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.memo
    ADD CONSTRAINT "REL_c3a02e516496db62a676a0bfb7" UNIQUE ("authorizationId");


--
-- Name: conversation REL_c3eb45de493217a6d0e225028f; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.conversation
    ADD CONSTRAINT "REL_c3eb45de493217a6d0e225028f" UNIQUE ("roomId");


--
-- Name: callout_framing REL_c3eee1b0c21294874daec15ad5; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_framing
    ADD CONSTRAINT "REL_c3eee1b0c21294874daec15ad5" UNIQUE ("linkId");


--
-- Name: space REL_c59c1beb254808dd32007de661; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space
    ADD CONSTRAINT "REL_c59c1beb254808dd32007de661" UNIQUE ("aboutId");


--
-- Name: organization_verification REL_c66eddab0caacb1ef8d46bcafd; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organization_verification
    ADD CONSTRAINT "REL_c66eddab0caacb1ef8d46bcafd" UNIQUE ("authorizationId");


--
-- Name: template REL_c6e4d1a07781a809ad3b3ee826; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template
    ADD CONSTRAINT "REL_c6e4d1a07781a809ad3b3ee826" UNIQUE ("calloutId");


--
-- Name: callout_framing REL_c9d7c2c4eb8a1d012ddc6605da; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_framing
    ADD CONSTRAINT "REL_c9d7c2c4eb8a1d012ddc6605da" UNIQUE ("authorizationId");


--
-- Name: platform REL_ca469f5ec53a7719d155d60aca; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform
    ADD CONSTRAINT "REL_ca469f5ec53a7719d155d60aca" UNIQUE ("libraryId");


--
-- Name: callout REL_cf776244b01436d8ca5cc76284; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout
    ADD CONSTRAINT "REL_cf776244b01436d8ca5cc76284" UNIQUE ("framingId");


--
-- Name: room REL_d1d94dd8e0c417b4188a05ccbc; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.room
    ADD CONSTRAINT "REL_d1d94dd8e0c417b4188a05ccbc" UNIQUE ("authorizationId");


--
-- Name: callout_contribution REL_d1e29afff9bc73a1e20e468e3f; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_contribution
    ADD CONSTRAINT "REL_d1e29afff9bc73a1e20e468e3f" UNIQUE ("memoId");


--
-- Name: whiteboard REL_d3b86160bb7d704212382b0ca4; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.whiteboard
    ADD CONSTRAINT "REL_d3b86160bb7d704212382b0ca4" UNIQUE ("authorizationId");


--
-- Name: file REL_d9e2dfcccf59233c17cc6bc641; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.file
    ADD CONSTRAINT "REL_d9e2dfcccf59233c17cc6bc641" UNIQUE ("authorizationId");


--
-- Name: template REL_dc4f33c8d24ef7a8af59aafc8b; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template
    ADD CONSTRAINT "REL_dc4f33c8d24ef7a8af59aafc8b" UNIQUE ("contentSpaceId");


--
-- Name: platform REL_dd88d373c64b04e24705d575c9; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform
    ADD CONSTRAINT "REL_dd88d373c64b04e24705d575c9" UNIQUE ("forumId");


--
-- Name: space REL_dea52ce918df6950019678fa35; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space
    ADD CONSTRAINT "REL_dea52ce918df6950019678fa35" UNIQUE ("templatesManagerId");


--
-- Name: callout_contribution REL_dfa86c46f509a61c6510536cd9; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_contribution
    ADD CONSTRAINT "REL_dfa86c46f509a61c6510536cd9" UNIQUE ("authorizationId");


--
-- Name: media_gallery REL_e0ee9bf6142bc19e9eff263824; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.media_gallery
    ADD CONSTRAINT "REL_e0ee9bf6142bc19e9eff263824" UNIQUE ("authorizationId");


--
-- Name: user_group REL_e8e32f1e59c349b406a4752e54; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_group
    ADD CONSTRAINT "REL_e8e32f1e59c349b406a4752e54" UNIQUE ("authorizationId");


--
-- Name: space REL_ea06eb8894469a0f262d929bf0; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space
    ADD CONSTRAINT "REL_ea06eb8894469a0f262d929bf0" UNIQUE ("collaborationId");


--
-- Name: templates_set REL_eb0176ef4b98c143322aa6f809; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.templates_set
    ADD CONSTRAINT "REL_eb0176ef4b98c143322aa6f809" UNIQUE ("authorizationId");


--
-- Name: tagset REL_eb59b98ee6ef26c993d0d75c83; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tagset
    ADD CONSTRAINT "REL_eb59b98ee6ef26c993d0d75c83" UNIQUE ("authorizationId");


--
-- Name: communication REL_eb99e588873c788a68a035478a; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.communication
    ADD CONSTRAINT "REL_eb99e588873c788a68a035478a" UNIQUE ("updatesId");


--
-- Name: template REL_eedeae5e63f9a9c3a0161541e9; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template
    ADD CONSTRAINT "REL_eedeae5e63f9a9c3a0161541e9" UNIQUE ("communityGuidelinesId");


--
-- Name: template REL_f09090a77e07377eefb3f731d9; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template
    ADD CONSTRAINT "REL_f09090a77e07377eefb3f731d9" UNIQUE ("whiteboardId");


--
-- Name: storage_bucket REL_f2f48b57269987b13b415a0058; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_bucket
    ADD CONSTRAINT "REL_f2f48b57269987b13b415a0058" UNIQUE ("authorizationId");


--
-- Name: storage_aggregator REL_f3b4d59c0b805c9c1ecb0070e1; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_aggregator
    ADD CONSTRAINT "REL_f3b4d59c0b805c9c1ecb0070e1" UNIQUE ("authorizationId");


--
-- Name: platform REL_f516dd9a46616999c7e9a6adc1; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform
    ADD CONSTRAINT "REL_f516dd9a46616999c7e9a6adc1" UNIQUE ("storageAggregatorId");


--
-- Name: callout_framing REL_f53e2d266432e58e538a366705; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_framing
    ADD CONSTRAINT "REL_f53e2d266432e58e538a366705" UNIQUE ("profileId");


--
-- Name: template REL_f58c3b144b6e010969e199beef; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template
    ADD CONSTRAINT "REL_f58c3b144b6e010969e199beef" UNIQUE ("profileId");


--
-- Name: collaboration REL_f67a2d25c945269d602c182fbc; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collaboration
    ADD CONSTRAINT "REL_f67a2d25c945269d602c182fbc" UNIQUE ("timelineId");


--
-- Name: user UQ_0742ec75e9fc10a1e393a3ef4c7; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public."user"
    ADD CONSTRAINT "UQ_0742ec75e9fc10a1e393a3ef4c7" UNIQUE ("authenticationID");


--
-- Name: activity UQ_07a39cea9426b689be25fd61ded; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.activity
    ADD CONSTRAINT "UQ_07a39cea9426b689be25fd61ded" UNIQUE ("rowId");


--
-- Name: space UQ_0f03c61020ea0dfa0198c60304d; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space
    ADD CONSTRAINT "UQ_0f03c61020ea0dfa0198c60304d" UNIQUE ("rowId");


--
-- Name: callout_framing UQ_1befc5c804ba6c5eb3eb713282e; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_framing
    ADD CONSTRAINT "UQ_1befc5c804ba6c5eb3eb713282e" UNIQUE ("pollId");


--
-- Name: media_gallery UQ_1f98def29bcf7b12442706430f9; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.media_gallery
    ADD CONSTRAINT "UQ_1f98def29bcf7b12442706430f9" UNIQUE ("storageBucketId");


--
-- Name: innovation_pack UQ_1fc637141a64418fb8220d46a84; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_pack
    ADD CONSTRAINT "UQ_1fc637141a64418fb8220d46a84" UNIQUE ("rowId");


--
-- Name: user UQ_266bc44a18601f893566962df69; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public."user"
    ADD CONSTRAINT "UQ_266bc44a18601f893566962df69" UNIQUE ("rowId");


--
-- Name: callout_contribution UQ_2d3269074b75ecd278858d8b6c9; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_contribution
    ADD CONSTRAINT "UQ_2d3269074b75ecd278858d8b6c9" UNIQUE ("collaboraDocumentId");


--
-- Name: platform UQ_373bf358abae7d8362e83646b66; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform
    ADD CONSTRAINT "UQ_373bf358abae7d8362e83646b66" UNIQUE ("messagingId");


--
-- Name: poll_option UQ_498bbf02ebeb7a9017866813347; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.poll_option
    ADD CONSTRAINT "UQ_498bbf02ebeb7a9017866813347" UNIQUE ("pollId", "sortOrder");


--
-- Name: in_app_notification UQ_4c6428607b038a5b96509f8c2e1; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.in_app_notification
    ADD CONSTRAINT "UQ_4c6428607b038a5b96509f8c2e1" UNIQUE ("rowId");


--
-- Name: actor UQ_5b434d551bb69f49f3beb53955d; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.actor
    ADD CONSTRAINT "UQ_5b434d551bb69f49f3beb53955d" UNIQUE ("profileId");


--
-- Name: innovation_hub UQ_8f35d04d098bb6c7c57a9a83ac2; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_hub
    ADD CONSTRAINT "UQ_8f35d04d098bb6c7c57a9a83ac2" UNIQUE (subdomain);


--
-- Name: template_content_space UQ_93791de89f18db45fe1e9bd5e5d; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template_content_space
    ADD CONSTRAINT "UQ_93791de89f18db45fe1e9bd5e5d" UNIQUE ("rowId");


--
-- Name: organization UQ_9fdd8f0bfe04a676822c7265e17; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organization
    ADD CONSTRAINT "UQ_9fdd8f0bfe04a676822c7265e17" UNIQUE ("rowId");


--
-- Name: actor UQ_a2afa3851ea733de932251b3a1f; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.actor
    ADD CONSTRAINT "UQ_a2afa3851ea733de932251b3a1f" UNIQUE ("authorizationId");


--
-- Name: virtual_contributor UQ_a643bc875218dd4abbf86bbf7fa; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.virtual_contributor
    ADD CONSTRAINT "UQ_a643bc875218dd4abbf86bbf7fa" UNIQUE ("rowId");


--
-- Name: poll_vote UQ_c3a1e0d8319f92349a8eafc4d5f; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.poll_vote
    ADD CONSTRAINT "UQ_c3a1e0d8319f92349a8eafc4d5f" UNIQUE ("createdBy", "pollId");


--
-- Name: callout_contribution UQ_c8dcb5c0d8ec78f673d1b0376d5; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_contribution
    ADD CONSTRAINT "UQ_c8dcb5c0d8ec78f673d1b0376d5" UNIQUE ("classificationId");


--
-- Name: conversation UQ_conversation_storageAggregatorId; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.conversation
    ADD CONSTRAINT "UQ_conversation_storageAggregatorId" UNIQUE ("storageAggregatorId");


--
-- Name: template UQ_d9a42feddd7089b159246887910; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template
    ADD CONSTRAINT "UQ_d9a42feddd7089b159246887910" UNIQUE ("rowId");


--
-- Name: callout_framing UQ_dbd3481be6d2fe514a7dbc158d3; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_framing
    ADD CONSTRAINT "UQ_dbd3481be6d2fe514a7dbc158d3" UNIQUE ("collaboraDocumentId");


--
-- Name: user UQ_e12875dfb3b1d92d7d7c5377e22; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public."user"
    ADD CONSTRAINT "UQ_e12875dfb3b1d92d7d7c5377e22" UNIQUE (email);


--
-- Name: platform_audit_entry UQ_platform_audit_entry_rowId; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform_audit_entry
    ADD CONSTRAINT "UQ_platform_audit_entry_rowId" UNIQUE ("rowId");


--
-- Name: device_push_token device_push_token_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.device_push_token
    ADD CONSTRAINT device_push_token_pkey PRIMARY KEY (id);


--
-- Name: file_backup_outbox file_backup_outbox_pkey; Type: CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.file_backup_outbox
    ADD CONSTRAINT file_backup_outbox_pkey PRIMARY KEY (id);


--
-- Name: IDX_01cf61a0048fa466394a9e47c2; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_01cf61a0048fa466394a9e47c2" ON public.conversation_membership USING btree ("actorId");


--
-- Name: IDX_0742ec75e9fc10a1e393a3ef4c; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_0742ec75e9fc10a1e393a3ef4c" ON public."user" USING btree ("authenticationID");


--
-- Name: IDX_285a9958dbcd10748d4470054d; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_285a9958dbcd10748d4470054d" ON public.conversation_membership USING btree ("conversationId");


--
-- Name: IDX_48cd51e911d1d7e13661ba4a05; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_48cd51e911d1d7e13661ba4a05" ON public.in_app_notification USING btree ("contributorActorId");


--
-- Name: IDX_82cb26926bb13032087af2b116; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_82cb26926bb13032087af2b116" ON public.invitation USING btree ("createdBy");


--
-- Name: IDX_8495fae86f13836b0745642baa; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_8495fae86f13836b0745642baa" ON public.application_questions USING btree ("applicationId");


--
-- Name: IDX_99f9db6d3dae2a0aebebbf8e10; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_99f9db6d3dae2a0aebebbf8e10" ON public.poll_vote USING btree ("pollId");


--
-- Name: IDX_a1200fcfcdab6145351545f26e; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_a1200fcfcdab6145351545f26e" ON public.poll_option USING btree ("pollId");


--
-- Name: IDX_activity_collaboration_visibility_created; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_activity_collaboration_visibility_created" ON public.activity USING btree ("collaborationID", visibility, "createdDate");


--
-- Name: IDX_actor_type; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_actor_type" ON public.actor USING btree (type);


--
-- Name: IDX_authorization_policy_parentAuthorizationPolicyId; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_authorization_policy_parentAuthorizationPolicyId" ON public.authorization_policy USING btree ("parentAuthorizationPolicyId");


--
-- Name: IDX_authorization_policy_type; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_authorization_policy_type" ON public.authorization_policy USING btree (type);


--
-- Name: IDX_callout_form_response_form_created_by; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_callout_form_response_form_created_by" ON public.callout_form_response USING btree ("formId", "createdBy");


--
-- Name: IDX_callout_form_response_form_row; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_callout_form_response_form_row" ON public.callout_form_response USING btree ("formId", "rowId");


--
-- Name: IDX_classification_entry_spaceAboutId; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_classification_entry_spaceAboutId" ON public.classification_entry USING btree ("spaceAboutId");


--
-- Name: IDX_device_push_token_token; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX "IDX_device_push_token_token" ON public.device_push_token USING btree (token);


--
-- Name: IDX_f4a4d364457d7cb4c31a0a64b5; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_f4a4d364457d7cb4c31a0a64b5" ON public.credential USING btree ("actorId");


--
-- Name: IDX_fe50118fd82e7fe2f74f986a19; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_fe50118fd82e7fe2f74f986a19" ON public.application_questions USING btree ("nvpId");


--
-- Name: IDX_file_externalID; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_file_externalID" ON public.file USING btree ("externalID");


--
-- Name: IDX_file_externalReference; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_file_externalReference" ON public.file USING btree ("externalReference") WHERE ("externalReference" IS NOT NULL);


--
-- Name: IDX_file_storageBucketId; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_file_storageBucketId" ON public.file USING btree ("storageBucketId");


--
-- Name: IDX_mcp_api_key_actorId; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_mcp_api_key_actorId" ON public.mcp_api_key USING btree ("actorId");


--
-- Name: IDX_mcp_api_key_keyHash; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX "IDX_mcp_api_key_keyHash" ON public.mcp_api_key USING btree ("keyHash");


--
-- Name: IDX_mcp_api_key_userId; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_mcp_api_key_userId" ON public.mcp_api_key USING btree ("userId");


--
-- Name: IDX_reaction_type_entityId_createdBy; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX "IDX_reaction_type_entityId_createdBy" ON public.reaction USING btree (type, "entityID", "createdBy");


--
-- Name: IDX_reference_profileId; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_reference_profileId" ON public.reference USING btree ("profileId");


--
-- Name: IDX_signing_attempt_memo_status; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_signing_attempt_memo_status" ON public.signing_attempt USING btree ("memoId", status);


--
-- Name: IDX_signing_attempt_signedDocumentId; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_signing_attempt_signedDocumentId" ON public.signing_attempt USING btree ("signedDocumentId");


--
-- Name: IDX_signing_attempt_snapshotDocumentId; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_signing_attempt_snapshotDocumentId" ON public.signing_attempt USING btree ("snapshotDocumentId");


--
-- Name: IDX_signing_attempt_status_createdDate; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_signing_attempt_status_createdDate" ON public.signing_attempt USING btree (status, "createdDate");


--
-- Name: IDX_signing_attempt_status_expiresAt; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_signing_attempt_status_expiresAt" ON public.signing_attempt USING btree (status, "expiresAt");


--
-- Name: IDX_tagset_profileId; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_tagset_profileId" ON public.tagset USING btree ("profileId");


--
-- Name: IDX_visual_profileId; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_visual_profileId" ON public.visual USING btree ("profileId");


--
-- Name: IDX_whiteboard_draft_expiry; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX "IDX_whiteboard_draft_expiry" ON public.whiteboard USING btree ("draftExpiresAt") WHERE ("draftExpiresAt" IS NOT NULL);


--
-- Name: UQ_actor_nameID_account; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX "UQ_actor_nameID_account" ON public.actor USING btree ("nameID") WHERE (type = 'account'::public.actor_type_enum);


--
-- Name: UQ_actor_nameID_organization; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX "UQ_actor_nameID_organization" ON public.actor USING btree ("nameID") WHERE (type = 'organization'::public.actor_type_enum);


--
-- Name: UQ_actor_nameID_user; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX "UQ_actor_nameID_user" ON public.actor USING btree ("nameID") WHERE (type = 'user'::public.actor_type_enum);


--
-- Name: UQ_actor_nameID_virtual_assistant; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX "UQ_actor_nameID_virtual_assistant" ON public.actor USING btree ("nameID") WHERE (type = 'virtual-assistant'::public.actor_type_enum);


--
-- Name: UQ_actor_nameID_virtual_contributor; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX "UQ_actor_nameID_virtual_contributor" ON public.actor USING btree ("nameID") WHERE (type = 'virtual-contributor'::public.actor_type_enum);


--
-- Name: UQ_file_externalReference_storageBucketId; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX "UQ_file_externalReference_storageBucketId" ON public.file USING btree ("externalReference", "storageBucketId") WHERE ("externalReference" IS NOT NULL);


--
-- Name: UQ_signing_attempt_clientStateHash; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX "UQ_signing_attempt_clientStateHash" ON public.signing_attempt USING btree ("clientStateHash");


--
-- Name: UQ_signing_attempt_correlationId; Type: INDEX; Schema: public; Owner: -
--

CREATE UNIQUE INDEX "UQ_signing_attempt_correlationId" ON public.signing_attempt USING btree ("correlationId");


--
-- Name: idx_file_backup_outbox_claim; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_file_backup_outbox_claim ON public.file_backup_outbox USING btree (priority DESC, "createdDate", "visibleAt") WHERE ((status)::text = 'pending'::text);


--
-- Name: idx_file_backup_outbox_done; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_file_backup_outbox_done ON public.file_backup_outbox USING btree ("createdDate") WHERE ((status)::text = 'done'::text);


--
-- Name: idx_file_backup_outbox_external; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_file_backup_outbox_external ON public.file_backup_outbox USING btree ("externalID");


--
-- Name: idx_file_backup_outbox_inprogress; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX idx_file_backup_outbox_inprogress ON public.file_backup_outbox USING btree ("claimedAt") WHERE ((status)::text = 'in_progress'::text);


--
-- Name: ix_platform_audit_entry_correlation; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX ix_platform_audit_entry_correlation ON public.platform_audit_entry USING btree ("correlationId") WHERE ("correlationId" IS NOT NULL);


--
-- Name: ix_platform_audit_entry_subject_category_created; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX ix_platform_audit_entry_subject_category_created ON public.platform_audit_entry USING btree ("subjectUserId", category, "createdDate" DESC);


--
-- Name: ix_platform_audit_entry_subject_category_rowid; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX ix_platform_audit_entry_subject_category_rowid ON public.platform_audit_entry USING btree ("subjectUserId", category, "rowId");


--
-- Name: ix_platform_audit_entry_subject_org_category_created; Type: INDEX; Schema: public; Owner: -
--

CREATE INDEX ix_platform_audit_entry_subject_org_category_created ON public.platform_audit_entry USING btree ("subjectOrganizationId", category, "createdDate") WHERE ("subjectOrganizationId" IS NOT NULL);


--
-- Name: role_set FK_00905b142498f63e76d38fb254e; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.role_set
    ADD CONSTRAINT "FK_00905b142498f63e76d38fb254e" FOREIGN KEY ("applicationFormId") REFERENCES public.form(id) ON DELETE SET NULL;


--
-- Name: conversation_membership FK_01cf61a0048fa466394a9e47c2c; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.conversation_membership
    ADD CONSTRAINT "FK_01cf61a0048fa466394a9e47c2c" FOREIGN KEY ("actorId") REFERENCES public.actor(id) ON DELETE CASCADE;


--
-- Name: post FK_042b9825d770d6b3009ae206c2f; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.post
    ADD CONSTRAINT "FK_042b9825d770d6b3009ae206c2f" FOREIGN KEY ("commentsId") REFERENCES public.room(id) ON DELETE SET NULL;


--
-- Name: storage_aggregator FK_0647707288c243e60091c8d8620; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_aggregator
    ADD CONSTRAINT "FK_0647707288c243e60091c8d8620" FOREIGN KEY ("directStorageId") REFERENCES public.storage_bucket(id) ON DELETE SET NULL;


--
-- Name: callout FK_0674c137336c2417df036053b65; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout
    ADD CONSTRAINT "FK_0674c137336c2417df036053b65" FOREIGN KEY ("classificationId") REFERENCES public.classification(id) ON DELETE SET NULL;


--
-- Name: link FK_07f249ac87502495710a62c5c01; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.link
    ADD CONSTRAINT "FK_07f249ac87502495710a62c5c01" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: callout FK_08d3fa19eb35058446dafa99192; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout
    ADD CONSTRAINT "FK_08d3fa19eb35058446dafa99192" FOREIGN KEY ("calloutsSetId") REFERENCES public.callouts_set(id) ON DELETE CASCADE;


--
-- Name: space FK_094f5ec727fe052956a11623640; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space
    ADD CONSTRAINT "FK_094f5ec727fe052956a11623640" FOREIGN KEY (id) REFERENCES public.actor(id) ON DELETE CASCADE;


--
-- Name: discussion FK_0de78853c1ee793f61bda7eff79; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.discussion
    ADD CONSTRAINT "FK_0de78853c1ee793f61bda7eff79" FOREIGN KEY ("forumId") REFERENCES public.forum(id) ON DELETE CASCADE;


--
-- Name: knowledge_base FK_0e8a8e02916c701eeed6bf866ad; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.knowledge_base
    ADD CONSTRAINT "FK_0e8a8e02916c701eeed6bf866ad" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE SET NULL;


--
-- Name: poll FK_0f5c276b165d753be4567194977; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.poll
    ADD CONSTRAINT "FK_0f5c276b165d753be4567194977" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: user FK_10458c50c10436b6d589b40e5ca; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public."user"
    ADD CONSTRAINT "FK_10458c50c10436b6d589b40e5ca" FOREIGN KEY ("storageAggregatorId") REFERENCES public.storage_aggregator(id) ON DELETE SET NULL;


--
-- Name: template_content_space FK_1101883dd80b6c54f3171979b99; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template_content_space
    ADD CONSTRAINT "FK_1101883dd80b6c54f3171979b99" FOREIGN KEY ("collaborationId") REFERENCES public.collaboration(id) ON DELETE SET NULL;


--
-- Name: visual FK_1104f3ef8497ca40d99b9f46b87; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.visual
    ADD CONSTRAINT "FK_1104f3ef8497ca40d99b9f46b87" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE CASCADE;


--
-- Name: storage_bucket FK_11d0ed50a26da5513f7e4347847; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_bucket
    ADD CONSTRAINT "FK_11d0ed50a26da5513f7e4347847" FOREIGN KEY ("storageAggregatorId") REFERENCES public.storage_aggregator(id) ON DELETE SET NULL;


--
-- Name: innovation_hub FK_156fd30246eb151b9d17716abf5; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_hub
    ADD CONSTRAINT "FK_156fd30246eb151b9d17716abf5" FOREIGN KEY ("accountId") REFERENCES public.account(id) ON DELETE SET NULL;


--
-- Name: collabora_document FK_180cd4e73943f2eb8016fd7c71e; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collabora_document
    ADD CONSTRAINT "FK_180cd4e73943f2eb8016fd7c71e" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE SET NULL;


--
-- Name: templates_manager FK_19ea19263c6016f411fb0082437; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.templates_manager
    ADD CONSTRAINT "FK_19ea19263c6016f411fb0082437" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: callout_framing FK_1befc5c804ba6c5eb3eb713282e; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_framing
    ADD CONSTRAINT "FK_1befc5c804ba6c5eb3eb713282e" FOREIGN KEY ("pollId") REFERENCES public.poll(id) ON DELETE SET NULL;


--
-- Name: organization_verification FK_1cc3b275fc2a9d9d9b0ae33b310; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organization_verification
    ADD CONSTRAINT "FK_1cc3b275fc2a9d9d9b0ae33b310" FOREIGN KEY ("lifecycleId") REFERENCES public.lifecycle(id) ON DELETE SET NULL;


--
-- Name: media_gallery FK_1f98def29bcf7b12442706430f9; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.media_gallery
    ADD CONSTRAINT "FK_1f98def29bcf7b12442706430f9" FOREIGN KEY ("storageBucketId") REFERENCES public.storage_bucket(id) ON DELETE SET NULL;


--
-- Name: callouts_set FK_211515f7e21e93136a6b905e84a; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callouts_set
    ADD CONSTRAINT "FK_211515f7e21e93136a6b905e84a" FOREIGN KEY ("tagsetTemplateSetId") REFERENCES public.tagset_template_set(id);


--
-- Name: callout_form_response FK_231c7cd00d13308aa091173c984; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_form_response
    ADD CONSTRAINT "FK_231c7cd00d13308aa091173c984" FOREIGN KEY ("createdBy") REFERENCES public."user"(id) ON DELETE SET NULL;


--
-- Name: license_policy FK_23d4d78ea8db637df031f86f030; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.license_policy
    ADD CONSTRAINT "FK_23d4d78ea8db637df031f86f030" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: authorization_policy FK_24b8950effd9ba78caa48ba76df; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.authorization_policy
    ADD CONSTRAINT "FK_24b8950effd9ba78caa48ba76df" FOREIGN KEY ("parentAuthorizationPolicyId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: collaboration FK_262ecf3f5d70b82a48336184251; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collaboration
    ADD CONSTRAINT "FK_262ecf3f5d70b82a48336184251" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: conversation_membership FK_285a9958dbcd10748d4470054d5; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.conversation_membership
    ADD CONSTRAINT "FK_285a9958dbcd10748d4470054d5" FOREIGN KEY ("conversationId") REFERENCES public.conversation(id) ON DELETE CASCADE;


--
-- Name: ai_persona FK_293f0d3ef60cb0ca0006044ecfd; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ai_persona
    ADD CONSTRAINT "FK_293f0d3ef60cb0ca0006044ecfd" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: licensing_framework FK_29b5cd2c555b47f80942dfa4aa7; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.licensing_framework
    ADD CONSTRAINT "FK_29b5cd2c555b47f80942dfa4aa7" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: callout_contribution FK_2d3269074b75ecd278858d8b6c9; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_contribution
    ADD CONSTRAINT "FK_2d3269074b75ecd278858d8b6c9" FOREIGN KEY ("collaboraDocumentId") REFERENCES public.collabora_document(id) ON DELETE SET NULL;


--
-- Name: discussion FK_2d8a3ca181c3f0346817685d21d; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.discussion
    ADD CONSTRAINT "FK_2d8a3ca181c3f0346817685d21d" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE SET NULL;


--
-- Name: reference FK_2f46c698fc4c19a8cc233c5f255; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.reference
    ADD CONSTRAINT "FK_2f46c698fc4c19a8cc233c5f255" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE CASCADE;


--
-- Name: user_settings FK_320cf6b7374f1204df6741bbb0c; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_settings
    ADD CONSTRAINT "FK_320cf6b7374f1204df6741bbb0c" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: callout_form FK_321286ea3f8efe406a41b70c9b7; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_form
    ADD CONSTRAINT "FK_321286ea3f8efe406a41b70c9b7" FOREIGN KEY ("framingId") REFERENCES public.callout_framing(id) ON DELETE CASCADE;


--
-- Name: space_about FK_35584de03c66d9d473cbbe9d372; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space_about
    ADD CONSTRAINT "FK_35584de03c66d9d473cbbe9d372" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE SET NULL;


--
-- Name: collaboration FK_35c6b1de6d4d89dfe8e9c85d771; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collaboration
    ADD CONSTRAINT "FK_35c6b1de6d4d89dfe8e9c85d771" FOREIGN KEY ("innovationFlowId") REFERENCES public.innovation_flow(id) ON DELETE SET NULL;


--
-- Name: callout FK_36b0da55acff774d0845aeb55f2; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout
    ADD CONSTRAINT "FK_36b0da55acff774d0845aeb55f2" FOREIGN KEY ("contributionDefaultsId") REFERENCES public.callout_contribution_defaults(id) ON DELETE SET NULL;


--
-- Name: innovation_hub FK_36c8905c2c6c59467c60d94fd8a; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_hub
    ADD CONSTRAINT "FK_36c8905c2c6c59467c60d94fd8a" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE SET NULL;


--
-- Name: platform FK_36d8347a558f81ced8a621fe509; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform
    ADD CONSTRAINT "FK_36d8347a558f81ced8a621fe509" FOREIGN KEY ("licensingFrameworkId") REFERENCES public.licensing_framework(id) ON DELETE SET NULL;


--
-- Name: platform FK_373bf358abae7d8362e83646b66; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform
    ADD CONSTRAINT "FK_373bf358abae7d8362e83646b66" FOREIGN KEY ("messagingId") REFERENCES public.messaging(id) ON DELETE CASCADE;


--
-- Name: library FK_3879db652f2421337691219ace8; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.library
    ADD CONSTRAINT "FK_3879db652f2421337691219ace8" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: invitation FK_3901850cc35d37a2f47c119cae6; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invitation
    ADD CONSTRAINT "FK_3901850cc35d37a2f47c119cae6" FOREIGN KEY ("invitedActorId") REFERENCES public.actor(id) ON DELETE CASCADE;


--
-- Name: post FK_390343b22abec869bf800419333; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.post
    ADD CONSTRAINT "FK_390343b22abec869bf800419333" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: user FK_390395c3d8592e3e8d8422ce853; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public."user"
    ADD CONSTRAINT "FK_390395c3d8592e3e8d8422ce853" FOREIGN KEY ("settingsId") REFERENCES public.user_settings(id) ON DELETE SET NULL;


--
-- Name: tagset FK_391d124a58a845b85a047acc9d3; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tagset
    ADD CONSTRAINT "FK_391d124a58a845b85a047acc9d3" FOREIGN KEY ("classificationId") REFERENCES public.classification(id) ON DELETE CASCADE;


--
-- Name: organization FK_395aa74996a1f978b4969d114b1; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organization
    ADD CONSTRAINT "FK_395aa74996a1f978b4969d114b1" FOREIGN KEY ("storageAggregatorId") REFERENCES public.storage_aggregator(id) ON DELETE SET NULL;


--
-- Name: in_app_notification FK_3a71f82d91a3809bd652cd80f1f; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.in_app_notification
    ADD CONSTRAINT "FK_3a71f82d91a3809bd652cd80f1f" FOREIGN KEY ("organizationID") REFERENCES public.organization(id) ON DELETE CASCADE;


--
-- Name: forum FK_3b0c92945f36d06f37de80285dd; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.forum
    ADD CONSTRAINT "FK_3b0c92945f36d06f37de80285dd" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: community FK_3b8f390d76263ef5996869da071; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.community
    ADD CONSTRAINT "FK_3b8f390d76263ef5996869da071" FOREIGN KEY ("roleSetId") REFERENCES public.role_set(id) ON DELETE SET NULL;


--
-- Name: link FK_3bfc8c1aaec1395cc148268d3cd; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.link
    ADD CONSTRAINT "FK_3bfc8c1aaec1395cc148268d3cd" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE SET NULL;


--
-- Name: community_guidelines FK_3d60fe4fa40d54bad7d51bb4bd1; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.community_guidelines
    ADD CONSTRAINT "FK_3d60fe4fa40d54bad7d51bb4bd1" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE SET NULL;


--
-- Name: memo FK_3eae185405c8e3a7d1828cf8639; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.memo
    ADD CONSTRAINT "FK_3eae185405c8e3a7d1828cf8639" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE SET NULL;


--
-- Name: space FK_3ef80ef55ba1a1d45e625ea8389; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space
    ADD CONSTRAINT "FK_3ef80ef55ba1a1d45e625ea8389" FOREIGN KEY ("licenseId") REFERENCES public.license(id) ON DELETE SET NULL;


--
-- Name: collabora_document FK_3f8c429460dfb60946fb2ea6973; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collabora_document
    ADD CONSTRAINT "FK_3f8c429460dfb60946fb2ea6973" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: whiteboard FK_3f9e9e2798d2a4d84b16ee8477c; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.whiteboard
    ADD CONSTRAINT "FK_3f9e9e2798d2a4d84b16ee8477c" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE SET NULL;


--
-- Name: virtual_contributor FK_409cc6ee5429588f868cd59a1de; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.virtual_contributor
    ADD CONSTRAINT "FK_409cc6ee5429588f868cd59a1de" FOREIGN KEY ("knowledgeBaseId") REFERENCES public.knowledge_base(id);


--
-- Name: platform FK_40f3ebb0c2a0b2a1557e67f8496; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform
    ADD CONSTRAINT "FK_40f3ebb0c2a0b2a1557e67f8496" FOREIGN KEY ("roleSetId") REFERENCES public.role_set(id) ON DELETE SET NULL;


--
-- Name: classification FK_42422fc4b9dfe4424046f12d8fd; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.classification
    ADD CONSTRAINT "FK_42422fc4b9dfe4424046f12d8fd" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: licensing_framework FK_427ff5dfcabbc692ed6d71acaea; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.licensing_framework
    ADD CONSTRAINT "FK_427ff5dfcabbc692ed6d71acaea" FOREIGN KEY ("licensePolicyId") REFERENCES public.license_policy(id) ON DELETE SET NULL;


--
-- Name: template FK_4318f97beabd362a8a09e9d3203; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template
    ADD CONSTRAINT "FK_4318f97beabd362a8a09e9d3203" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: profile FK_432056041df0e4337b17ff7b09d; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.profile
    ADD CONSTRAINT "FK_432056041df0e4337b17ff7b09d" FOREIGN KEY ("locationId") REFERENCES public.location(id) ON DELETE SET NULL;


--
-- Name: in_app_notification FK_439dd686c1912533c380b783f0b; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.in_app_notification
    ADD CONSTRAINT "FK_439dd686c1912533c380b783f0b" FOREIGN KEY ("roomID") REFERENCES public.room(id) ON DELETE CASCADE;


--
-- Name: discussion FK_4555dccdda9ba57d8e3a634cd0d; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.discussion
    ADD CONSTRAINT "FK_4555dccdda9ba57d8e3a634cd0d" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: callout_framing FK_471fa4cb18d52aafe50e51dfe11; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_framing
    ADD CONSTRAINT "FK_471fa4cb18d52aafe50e51dfe11" FOREIGN KEY ("mediaGalleryId") REFERENCES public.media_gallery(id) ON DELETE SET NULL;


--
-- Name: organization FK_472c1f99a32def1b0abb219cd67; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organization
    ADD CONSTRAINT "FK_472c1f99a32def1b0abb219cd67" FOREIGN KEY (id) REFERENCES public.actor(id) ON DELETE CASCADE;


--
-- Name: in_app_notification FK_48cd51e911d1d7e13661ba4a05b; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.in_app_notification
    ADD CONSTRAINT "FK_48cd51e911d1d7e13661ba4a05b" FOREIGN KEY ("contributorActorId") REFERENCES public.actor(id) ON DELETE CASCADE;


--
-- Name: profile FK_4a1c74fd2a61b32d9d9500e0650; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.profile
    ADD CONSTRAINT "FK_4a1c74fd2a61b32d9d9500e0650" FOREIGN KEY ("storageBucketId") REFERENCES public.storage_bucket(id) ON DELETE SET NULL;


--
-- Name: visual FK_4fbd109f9bb84f58b7a3c60649c; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.visual
    ADD CONSTRAINT "FK_4fbd109f9bb84f58b7a3c60649c" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: innovation_pack FK_51014590f9644e6ff9e0536f40f; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_pack
    ADD CONSTRAINT "FK_51014590f9644e6ff9e0536f40f" FOREIGN KEY ("accountId") REFERENCES public.account(id) ON DELETE CASCADE;


--
-- Name: discussion FK_5337074c9b818bb63e6f314c808; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.discussion
    ADD CONSTRAINT "FK_5337074c9b818bb63e6f314c808" FOREIGN KEY ("commentsId") REFERENCES public.room(id) ON DELETE SET NULL;


--
-- Name: account FK_54115ee388cdb6d86bb4bf5b2ea; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.account
    ADD CONSTRAINT "FK_54115ee388cdb6d86bb4bf5b2ea" FOREIGN KEY (id) REFERENCES public.actor(id) ON DELETE CASCADE;


--
-- Name: platform_invitation FK_562dce4a08bb214f08107b3631e; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform_invitation
    ADD CONSTRAINT "FK_562dce4a08bb214f08107b3631e" FOREIGN KEY ("roleSetId") REFERENCES public.role_set(id) ON DELETE CASCADE;


--
-- Name: timeline FK_56aae15a664b2889a1a11c2cf82; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.timeline
    ADD CONSTRAINT "FK_56aae15a664b2889a1a11c2cf82" FOREIGN KEY ("calendarId") REFERENCES public.calendar(id) ON DELETE SET NULL;


--
-- Name: application FK_56f5614fff0028d403704995822; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.application
    ADD CONSTRAINT "FK_56f5614fff0028d403704995822" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: callout_form_response FK_594363bc5a74480012912b6153f; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_form_response
    ADD CONSTRAINT "FK_594363bc5a74480012912b6153f" FOREIGN KEY ("formId") REFERENCES public.callout_form(id) ON DELETE CASCADE;


--
-- Name: organization FK_5a72d5b37312bac2e0a01157185; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organization
    ADD CONSTRAINT "FK_5a72d5b37312bac2e0a01157185" FOREIGN KEY ("verificationId") REFERENCES public.organization_verification(id) ON DELETE SET NULL;


--
-- Name: actor FK_5b434d551bb69f49f3beb53955d; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.actor
    ADD CONSTRAINT "FK_5b434d551bb69f49f3beb53955d" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE SET NULL;


--
-- Name: callout_contribution FK_5e34f9a356f6254b8da24f8947b; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_contribution
    ADD CONSTRAINT "FK_5e34f9a356f6254b8da24f8947b" FOREIGN KEY ("whiteboardId") REFERENCES public.whiteboard(id) ON DELETE SET NULL;


--
-- Name: innovation_pack FK_5facd6d188068a5a1c5b6f07fc3; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_pack
    ADD CONSTRAINT "FK_5facd6d188068a5a1c5b6f07fc3" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE SET NULL;


--
-- Name: timeline FK_5fe58ece01b48496aebc04733da; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.timeline
    ADD CONSTRAINT "FK_5fe58ece01b48496aebc04733da" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: in_app_notification FK_60085ab32808bc5f628fe3ca587; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.in_app_notification
    ADD CONSTRAINT "FK_60085ab32808bc5f628fe3ca587" FOREIGN KEY ("spaceID") REFERENCES public.space(id) ON DELETE CASCADE;


--
-- Name: knowledge_base FK_610fe23f4b0c4d8e38f0d0fbf34; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.knowledge_base
    ADD CONSTRAINT "FK_610fe23f4b0c4d8e38f0d0fbf34" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: callout FK_6289dee12effb51320051c6f1fc; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout
    ADD CONSTRAINT "FK_6289dee12effb51320051c6f1fc" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: callout FK_62ed316cda7b75735b20307b47e; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout
    ADD CONSTRAINT "FK_62ed316cda7b75735b20307b47e" FOREIGN KEY ("commentsId") REFERENCES public.room(id) ON DELETE SET NULL;


--
-- Name: tagset FK_644155610ddc40dc4e19781c8f0; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tagset
    ADD CONSTRAINT "FK_644155610ddc40dc4e19781c8f0" FOREIGN KEY ("tagsetTemplateId") REFERENCES public.tagset_template(id);


--
-- Name: role FK_66d695b73839e9b66ff1350d34f; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.role
    ADD CONSTRAINT "FK_66d695b73839e9b66ff1350d34f" FOREIGN KEY ("roleSetId") REFERENCES public.role_set(id) ON DELETE CASCADE;


--
-- Name: poll_vote FK_66e630ffddf3da89979811fe739; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.poll_vote
    ADD CONSTRAINT "FK_66e630ffddf3da89979811fe739" FOREIGN KEY ("createdBy") REFERENCES public."user"(id) ON DELETE CASCADE;


--
-- Name: community_guidelines FK_684b272e6f7459439d41d2879ee; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.community_guidelines
    ADD CONSTRAINT "FK_684b272e6f7459439d41d2879ee" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: space FK_68fa2c2b00cc1ed77e7c225e8ba; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space
    ADD CONSTRAINT "FK_68fa2c2b00cc1ed77e7c225e8ba" FOREIGN KEY ("communityId") REFERENCES public.community(id) ON DELETE SET NULL;


--
-- Name: user_group FK_694ebec955a90e999d9926b7da8; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_group
    ADD CONSTRAINT "FK_694ebec955a90e999d9926b7da8" FOREIGN KEY ("organizationId") REFERENCES public.organization(id) ON DELETE CASCADE;


--
-- Name: invitation FK_6a3b86c6db10582baae7058f5b9; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invitation
    ADD CONSTRAINT "FK_6a3b86c6db10582baae7058f5b9" FOREIGN KEY ("roleSetId") REFERENCES public.role_set(id) ON DELETE CASCADE;


--
-- Name: space FK_6bdeffaf6ea6159b4672a2aed70; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space
    ADD CONSTRAINT "FK_6bdeffaf6ea6159b4672a2aed70" FOREIGN KEY ("accountId") REFERENCES public.account(id) ON DELETE SET NULL;


--
-- Name: template_content_space FK_6c3991ba75f25e07d478a6296dd; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template_content_space
    ADD CONSTRAINT "FK_6c3991ba75f25e07d478a6296dd" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: in_app_notification FK_6df3d947b625cf6bd2ed856f632; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.in_app_notification
    ADD CONSTRAINT "FK_6df3d947b625cf6bd2ed856f632" FOREIGN KEY ("contributionID") REFERENCES public.callout_contribution(id) ON DELETE CASCADE;


--
-- Name: calendar FK_6e74d59afda096b68d12a699691; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.calendar
    ADD CONSTRAINT "FK_6e74d59afda096b68d12a699691" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: community FK_6e7584bfb417bd0f8e8696ab585; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.community
    ADD CONSTRAINT "FK_6e7584bfb417bd0f8e8696ab585" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: callout_contribution FK_7370de8eb79ed00b0d403f2299a; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_contribution
    ADD CONSTRAINT "FK_7370de8eb79ed00b0d403f2299a" FOREIGN KEY ("calloutId") REFERENCES public.callout(id) ON DELETE CASCADE;


--
-- Name: innovation_flow_state FK_73db98435e680e2a2dada61e815; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_flow_state
    ADD CONSTRAINT "FK_73db98435e680e2a2dada61e815" FOREIGN KEY ("innovationFlowId") REFERENCES public.innovation_flow(id) ON DELETE CASCADE;


--
-- Name: reference FK_73e8ae665a49366ca7e2866a45d; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.reference
    ADD CONSTRAINT "FK_73e8ae665a49366ca7e2866a45d" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: innovation_flow_state FK_73ec365c49d64b4fb4ab7e3d44c; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_flow_state
    ADD CONSTRAINT "FK_73ec365c49d64b4fb4ab7e3d44c" FOREIGN KEY ("defaultCalloutTemplateId") REFERENCES public.template(id) ON DELETE SET NULL;


--
-- Name: ai_persona FK_7460caf8dad74c0a302af76b1d5; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ai_persona
    ADD CONSTRAINT "FK_7460caf8dad74c0a302af76b1d5" FOREIGN KEY ("aiServerId") REFERENCES public.ai_server(id);


--
-- Name: in_app_notification FK_75c3fa6ba71954e8586bfdbe725; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.in_app_notification
    ADD CONSTRAINT "FK_75c3fa6ba71954e8586bfdbe725" FOREIGN KEY ("calloutID") REFERENCES public.callout(id) ON DELETE CASCADE;


--
-- Name: virtual_contributor FK_7a962c9b04b0d197bc3c93262a7; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.virtual_contributor
    ADD CONSTRAINT "FK_7a962c9b04b0d197bc3c93262a7" FOREIGN KEY ("accountId") REFERENCES public.account(id) ON DELETE SET NULL;


--
-- Name: templates_manager FK_7ba875eee72ec5fcbe2355124df; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.templates_manager
    ADD CONSTRAINT "FK_7ba875eee72ec5fcbe2355124df" FOREIGN KEY ("templatesSetId") REFERENCES public.templates_set(id) ON DELETE SET NULL;


--
-- Name: callout_framing FK_7c71c36a3eba63b8b52b30eb25d; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_framing
    ADD CONSTRAINT "FK_7c71c36a3eba63b8b52b30eb25d" FOREIGN KEY ("memoId") REFERENCES public.memo(id) ON DELETE SET NULL;


--
-- Name: application FK_7ec2857c7d8d16432ffca1cb3d9; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.application
    ADD CONSTRAINT "FK_7ec2857c7d8d16432ffca1cb3d9" FOREIGN KEY ("lifecycleId") REFERENCES public.lifecycle(id) ON DELETE SET NULL;


--
-- Name: community FK_7fbe50fa78a37776ad962cb7643; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.community
    ADD CONSTRAINT "FK_7fbe50fa78a37776ad962cb7643" FOREIGN KEY ("communicationId") REFERENCES public.communication(id) ON DELETE SET NULL;


--
-- Name: calendar_event FK_80ab7835e1749581a27462eb87f; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.calendar_event
    ADD CONSTRAINT "FK_80ab7835e1749581a27462eb87f" FOREIGN KEY ("calendarId") REFERENCES public.calendar(id) ON DELETE CASCADE;


--
-- Name: collabora_document FK_8197b90a8fb52b11224cf82afd8; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collabora_document
    ADD CONSTRAINT "FK_8197b90a8fb52b11224cf82afd8" FOREIGN KEY ("documentId") REFERENCES public.file(id) ON DELETE SET NULL;


--
-- Name: platform FK_81f92b22d30540102e9654e892c; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform
    ADD CONSTRAINT "FK_81f92b22d30540102e9654e892c" FOREIGN KEY ("templatesManagerId") REFERENCES public.templates_manager(id) ON DELETE SET NULL;


--
-- Name: tagset FK_81fc213b2d9ad0cddeab1a9ce64; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tagset
    ADD CONSTRAINT "FK_81fc213b2d9ad0cddeab1a9ce64" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE CASCADE;


--
-- Name: invitation FK_82cb26926bb13032087af2b116a; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invitation
    ADD CONSTRAINT "FK_82cb26926bb13032087af2b116a" FOREIGN KEY ("createdBy") REFERENCES public.actor(id) ON DELETE SET NULL;


--
-- Name: space_about FK_830c5cd4eda4b4ba8e297101c73; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space_about
    ADD CONSTRAINT "FK_830c5cd4eda4b4ba8e297101c73" FOREIGN KEY ("guidelinesId") REFERENCES public.community_guidelines(id) ON DELETE SET NULL;


--
-- Name: account FK_8339e62882f239dc00ff5866f8c; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.account
    ADD CONSTRAINT "FK_8339e62882f239dc00ff5866f8c" FOREIGN KEY ("licenseId") REFERENCES public.license(id) ON DELETE SET NULL;


--
-- Name: innovation_flow_state FK_83d9f1d85d3ca51828168ea3367; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_flow_state
    ADD CONSTRAINT "FK_83d9f1d85d3ca51828168ea3367" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: application_questions FK_8495fae86f13836b0745642baa8; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.application_questions
    ADD CONSTRAINT "FK_8495fae86f13836b0745642baa8" FOREIGN KEY ("applicationId") REFERENCES public.application(id) ON UPDATE CASCADE ON DELETE CASCADE;


--
-- Name: file FK_851e50ec4be7c62a1f9b9a430bf; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.file
    ADD CONSTRAINT "FK_851e50ec4be7c62a1f9b9a430bf" FOREIGN KEY ("storageBucketId") REFERENCES public.storage_bucket(id) ON DELETE CASCADE;


--
-- Name: organization FK_857684833bbd26eff72f97bcfdb; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organization
    ADD CONSTRAINT "FK_857684833bbd26eff72f97bcfdb" FOREIGN KEY ("roleSetId") REFERENCES public.role_set(id) ON DELETE SET NULL;


--
-- Name: innovation_flow FK_858fd06a671b804765d91251e6c; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_flow
    ADD CONSTRAINT "FK_858fd06a671b804765d91251e6c" FOREIGN KEY ("flowStatesTagsetTemplateId") REFERENCES public.tagset_template(id) ON DELETE SET NULL;


--
-- Name: role_set FK_86acc254af20d20c9d87c3503d5; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.role_set
    ADD CONSTRAINT "FK_86acc254af20d20c9d87c3503d5" FOREIGN KEY ("parentRoleSetId") REFERENCES public.role_set(id) ON DELETE SET NULL;


--
-- Name: push_subscription FK_8a227cbc3dc43c0d56117ea1563; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.push_subscription
    ADD CONSTRAINT "FK_8a227cbc3dc43c0d56117ea1563" FOREIGN KEY ("userId") REFERENCES public."user"(id) ON DELETE CASCADE;


--
-- Name: innovation_pack FK_8af8122897b05315e7eb8925253; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_pack
    ADD CONSTRAINT "FK_8af8122897b05315e7eb8925253" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: callout_framing FK_8bc0e1f40be5816d3a593cbf7fa; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_framing
    ADD CONSTRAINT "FK_8bc0e1f40be5816d3a593cbf7fa" FOREIGN KEY ("whiteboardId") REFERENCES public.whiteboard(id) ON DELETE SET NULL;


--
-- Name: in_app_notification FK_8bf8b7bba9aab93abcaa4238820; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.in_app_notification
    ADD CONSTRAINT "FK_8bf8b7bba9aab93abcaa4238820" FOREIGN KEY ("calendarEventID") REFERENCES public.calendar_event(id) ON DELETE CASCADE;


--
-- Name: space_about FK_8ce1fdaa7405b062b0102ce5f12; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space_about
    ADD CONSTRAINT "FK_8ce1fdaa7405b062b0102ce5f12" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: calendar_event FK_8ee86afa2808a4ab523b9ee6c5e; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.calendar_event
    ADD CONSTRAINT "FK_8ee86afa2808a4ab523b9ee6c5e" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: callouts_set FK_8f3fd7a83451183166aac4ad02f; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callouts_set
    ADD CONSTRAINT "FK_8f3fd7a83451183166aac4ad02f" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: application FK_8fb220ad1ac1f9c86ec39d134e4; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.application
    ADD CONSTRAINT "FK_8fb220ad1ac1f9c86ec39d134e4" FOREIGN KEY ("roleSetId") REFERENCES public.role_set(id) ON DELETE CASCADE;


--
-- Name: calendar_event FK_9349e137959f3ca5818c2e62b3f; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.calendar_event
    ADD CONSTRAINT "FK_9349e137959f3ca5818c2e62b3f" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE SET NULL;


--
-- Name: account FK_950221e932175dc7cf7c0064887; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.account
    ADD CONSTRAINT "FK_950221e932175dc7cf7c0064887" FOREIGN KEY ("storageAggregatorId") REFERENCES public.storage_aggregator(id) ON DELETE SET NULL;


--
-- Name: innovation_flow FK_96a8cbe1706f459fd7d883be9bd; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_flow
    ADD CONSTRAINT "FK_96a8cbe1706f459fd7d883be9bd" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE SET NULL;


--
-- Name: tagset_template FK_96f23f044acf305c1699e0319d2; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tagset_template
    ADD CONSTRAINT "FK_96f23f044acf305c1699e0319d2" FOREIGN KEY ("tagsetTemplateSetId") REFERENCES public.tagset_template_set(id) ON DELETE CASCADE;


--
-- Name: post FK_970844fcd10c2b6df7c1b49eacf; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.post
    ADD CONSTRAINT "FK_970844fcd10c2b6df7c1b49eacf" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE SET NULL;


--
-- Name: knowledge_base FK_970b16bb8c1f8daee6135b00c82; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.knowledge_base
    ADD CONSTRAINT "FK_970b16bb8c1f8daee6135b00c82" FOREIGN KEY ("calloutsSetId") REFERENCES public.callouts_set(id) ON DELETE SET NULL;


--
-- Name: callout_contribution FK_97fefc97fb254c30577696e1c0a; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_contribution
    ADD CONSTRAINT "FK_97fefc97fb254c30577696e1c0a" FOREIGN KEY ("postId") REFERENCES public.post(id) ON DELETE SET NULL;


--
-- Name: space FK_980c4643d7d9de1b97bc39f5185; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space
    ADD CONSTRAINT "FK_980c4643d7d9de1b97bc39f5185" FOREIGN KEY ("storageAggregatorId") REFERENCES public.storage_aggregator(id) ON DELETE SET NULL;


--
-- Name: user_group FK_9912e4cfc1e09848a392a651514; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_group
    ADD CONSTRAINT "FK_9912e4cfc1e09848a392a651514" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE SET NULL;


--
-- Name: poll_vote FK_99f9db6d3dae2a0aebebbf8e10a; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.poll_vote
    ADD CONSTRAINT "FK_99f9db6d3dae2a0aebebbf8e10a" FOREIGN KEY ("pollId") REFERENCES public.poll(id) ON DELETE CASCADE;


--
-- Name: template_content_space FK_9d01f912e7465553e45a551509b; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template_content_space
    ADD CONSTRAINT "FK_9d01f912e7465553e45a551509b" FOREIGN KEY ("aboutId") REFERENCES public.space_about(id) ON DELETE SET NULL;


--
-- Name: ai_server FK_9d520fa5fed56042918e48fc4b5; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.ai_server
    ADD CONSTRAINT "FK_9d520fa5fed56042918e48fc4b5" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: template_default FK_9dbeb9326140b3ce01c1037efee; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template_default
    ADD CONSTRAINT "FK_9dbeb9326140b3ce01c1037efee" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: collaboration FK_9e1ebbc0972fa354d33b67a1a02; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collaboration
    ADD CONSTRAINT "FK_9e1ebbc0972fa354d33b67a1a02" FOREIGN KEY ("calloutsSetId") REFERENCES public.callouts_set(id) ON DELETE SET NULL;


--
-- Name: template_content_space FK_9e2017ee8cfa420bcac748b85db; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template_content_space
    ADD CONSTRAINT "FK_9e2017ee8cfa420bcac748b85db" FOREIGN KEY ("parentSpaceId") REFERENCES public.template_content_space(id);


--
-- Name: platform FK_9f621c51dd854634d8766a9cfaf; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform
    ADD CONSTRAINT "FK_9f621c51dd854634d8766a9cfaf" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: license_plan FK_9f99adf29316d6aa1d0e8ecae54; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.license_plan
    ADD CONSTRAINT "FK_9f99adf29316d6aa1d0e8ecae54" FOREIGN KEY ("licensingFrameworkId") REFERENCES public.licensing_framework(id) ON DELETE CASCADE;


--
-- Name: file FK_9fb9257b14ec21daf5bc9aa4c8e; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.file
    ADD CONSTRAINT "FK_9fb9257b14ec21daf5bc9aa4c8e" FOREIGN KEY ("tagsetId") REFERENCES public.tagset(id) ON DELETE SET NULL;


--
-- Name: user_group FK_9fcc131f256e969d773327f07cb; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_group
    ADD CONSTRAINT "FK_9fcc131f256e969d773327f07cb" FOREIGN KEY ("communityId") REFERENCES public.community(id) ON DELETE CASCADE;


--
-- Name: poll_option FK_a1200fcfcdab6145351545f26ea; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.poll_option
    ADD CONSTRAINT "FK_a1200fcfcdab6145351545f26ea" FOREIGN KEY ("pollId") REFERENCES public.poll(id) ON DELETE CASCADE;


--
-- Name: innovation_pack FK_a1441e46c8d36090e1f6477cea5; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_pack
    ADD CONSTRAINT "FK_a1441e46c8d36090e1f6477cea5" FOREIGN KEY ("templatesSetId") REFERENCES public.templates_set(id) ON DELETE SET NULL;


--
-- Name: communication FK_a20c5901817dd09d5906537e087; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.communication
    ADD CONSTRAINT "FK_a20c5901817dd09d5906537e087" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: actor FK_a2afa3851ea733de932251b3a1f; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.actor
    ADD CONSTRAINT "FK_a2afa3851ea733de932251b3a1f" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: conversation FK_a6cdd15ca94945e57a3abbf64d1; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.conversation
    ADD CONSTRAINT "FK_a6cdd15ca94945e57a3abbf64d1" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: innovation_flow FK_a6e050daa4c7a3ab1e411c36517; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_flow
    ADD CONSTRAINT "FK_a6e050daa4c7a3ab1e411c36517" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: in_app_notification FK_a84dd5170304562dbd58b37521e; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.in_app_notification
    ADD CONSTRAINT "FK_a84dd5170304562dbd58b37521e" FOREIGN KEY ("receiverID") REFERENCES public."user"(id) ON DELETE CASCADE;


--
-- Name: profile FK_a96475631aba7dce41db03cc8b2; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.profile
    ADD CONSTRAINT "FK_a96475631aba7dce41db03cc8b2" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: collaboration FK_aa5815c9577533141cbc4aebe9f; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collaboration
    ADD CONSTRAINT "FK_aa5815c9577533141cbc4aebe9f" FOREIGN KEY ("licenseId") REFERENCES public.license(id) ON DELETE SET NULL;


--
-- Name: role_set FK_b038f74c8d4eadb839e78b99ce5; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.role_set
    ADD CONSTRAINT "FK_b038f74c8d4eadb839e78b99ce5" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: invitation FK_b0c80ccf319a1c7a7af12b39987; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invitation
    ADD CONSTRAINT "FK_b0c80ccf319a1c7a7af12b39987" FOREIGN KEY ("lifecycleId") REFERENCES public.lifecycle(id) ON DELETE SET NULL;


--
-- Name: invitation FK_b132226941570cb650a4023d493; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.invitation
    ADD CONSTRAINT "FK_b132226941570cb650a4023d493" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: in_app_notification FK_b2f1dc00232220031a6921da1b9; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.in_app_notification
    ADD CONSTRAINT "FK_b2f1dc00232220031a6921da1b9" FOREIGN KEY ("invitationID") REFERENCES public.invitation(id) ON DELETE CASCADE;


--
-- Name: innovation_hub FK_b411e4f27d77a96eccdabbf4b45; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.innovation_hub
    ADD CONSTRAINT "FK_b411e4f27d77a96eccdabbf4b45" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: application FK_b4ae3fea4a24b4be1a86dacf8a2; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.application
    ADD CONSTRAINT "FK_b4ae3fea4a24b4be1a86dacf8a2" FOREIGN KEY ("userId") REFERENCES public."user"(id) ON DELETE CASCADE;


--
-- Name: calendar_event FK_b5069b11030e9608ee4468f850d; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.calendar_event
    ADD CONSTRAINT "FK_b5069b11030e9608ee4468f850d" FOREIGN KEY ("commentsId") REFERENCES public.room(id) ON DELETE SET NULL;


--
-- Name: template_default FK_b6617b64c6ea8ebb24947ddbd45; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template_default
    ADD CONSTRAINT "FK_b6617b64c6ea8ebb24947ddbd45" FOREIGN KEY ("templateId") REFERENCES public.template(id) ON DELETE SET NULL;


--
-- Name: storage_aggregator FK_b80c28f5335ab5442f63c644d94; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_aggregator
    ADD CONSTRAINT "FK_b80c28f5335ab5442f63c644d94" FOREIGN KEY ("parentStorageAggregatorId") REFERENCES public.storage_aggregator(id) ON DELETE SET NULL;


--
-- Name: virtual_contributor FK_b81a1ab0eb4d1a0dfeec54faf0b; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.virtual_contributor
    ADD CONSTRAINT "FK_b81a1ab0eb4d1a0dfeec54faf0b" FOREIGN KEY (id) REFERENCES public.actor(id) ON DELETE CASCADE;


--
-- Name: in_app_notification FK_b8fe43c84d0f765bba5f6bd054d; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.in_app_notification
    ADD CONSTRAINT "FK_b8fe43c84d0f765bba5f6bd054d" FOREIGN KEY ("applicationID") REFERENCES public.application(id) ON DELETE CASCADE;


--
-- Name: license_entitlement FK_badab780c9f3e196d98ab324686; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.license_entitlement
    ADD CONSTRAINT "FK_badab780c9f3e196d98ab324686" FOREIGN KEY ("licenseId") REFERENCES public.license(id) ON DELETE CASCADE;


--
-- Name: callout_contribution FK_bdf2d0eced5c95968a85caaaaee; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_contribution
    ADD CONSTRAINT "FK_bdf2d0eced5c95968a85caaaaee" FOREIGN KEY ("linkId") REFERENCES public.link(id) ON DELETE SET NULL;


--
-- Name: license FK_bfd01743815f0dd68ac1c5c45c0; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.license
    ADD CONSTRAINT "FK_bfd01743815f0dd68ac1c5c45c0" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: platform_invitation FK_c0448d2c992a62c9c11bd0f1422; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform_invitation
    ADD CONSTRAINT "FK_c0448d2c992a62c9c11bd0f1422" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: template_default FK_c1135fa45c07ba625e1db9f93bd; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template_default
    ADD CONSTRAINT "FK_c1135fa45c07ba625e1db9f93bd" FOREIGN KEY ("templatesManagerId") REFERENCES public.templates_manager(id);


--
-- Name: role_set FK_c25bfb0c837427dd54e250b240e; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.role_set
    ADD CONSTRAINT "FK_c25bfb0c837427dd54e250b240e" FOREIGN KEY ("licenseId") REFERENCES public.license(id) ON DELETE SET NULL;


--
-- Name: memo FK_c3a02e516496db62a676a0bfb74; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.memo
    ADD CONSTRAINT "FK_c3a02e516496db62a676a0bfb74" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: conversation FK_c3eb45de493217a6d0e225028fa; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.conversation
    ADD CONSTRAINT "FK_c3eb45de493217a6d0e225028fa" FOREIGN KEY ("roomId") REFERENCES public.room(id) ON DELETE CASCADE;


--
-- Name: callout_framing FK_c3eee1b0c21294874daec15ad59; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_framing
    ADD CONSTRAINT "FK_c3eee1b0c21294874daec15ad59" FOREIGN KEY ("linkId") REFERENCES public.link(id) ON DELETE SET NULL;


--
-- Name: space FK_c59c1beb254808dd32007de6617; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space
    ADD CONSTRAINT "FK_c59c1beb254808dd32007de6617" FOREIGN KEY ("aboutId") REFERENCES public.space_about(id) ON DELETE SET NULL;


--
-- Name: organization_verification FK_c66eddab0caacb1ef8d46bcafdb; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.organization_verification
    ADD CONSTRAINT "FK_c66eddab0caacb1ef8d46bcafdb" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: template FK_c6e4d1a07781a809ad3b3ee8265; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template
    ADD CONSTRAINT "FK_c6e4d1a07781a809ad3b3ee8265" FOREIGN KEY ("calloutId") REFERENCES public.callout(id) ON DELETE SET NULL;


--
-- Name: template FK_c7f54e6269c013d9c273f025edd; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template
    ADD CONSTRAINT "FK_c7f54e6269c013d9c273f025edd" FOREIGN KEY ("templatesSetId") REFERENCES public.templates_set(id);


--
-- Name: callout_contribution FK_c8dcb5c0d8ec78f673d1b0376d5; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_contribution
    ADD CONSTRAINT "FK_c8dcb5c0d8ec78f673d1b0376d5" FOREIGN KEY ("classificationId") REFERENCES public.classification(id) ON DELETE SET NULL;


--
-- Name: callout_framing FK_c9d7c2c4eb8a1d012ddc6605da9; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_framing
    ADD CONSTRAINT "FK_c9d7c2c4eb8a1d012ddc6605da9" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: platform FK_ca469f5ec53a7719d155d60aca1; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform
    ADD CONSTRAINT "FK_ca469f5ec53a7719d155d60aca1" FOREIGN KEY ("libraryId") REFERENCES public.library(id) ON DELETE SET NULL;


--
-- Name: user FK_cace4a159ff9f2512dd42373760; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public."user"
    ADD CONSTRAINT "FK_cace4a159ff9f2512dd42373760" FOREIGN KEY (id) REFERENCES public.actor(id) ON DELETE CASCADE;


--
-- Name: messaging FK_cd19918afcd5c69eca4c307961c; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.messaging
    ADD CONSTRAINT "FK_cd19918afcd5c69eca4c307961c" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: callout FK_cf776244b01436d8ca5cc762848; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout
    ADD CONSTRAINT "FK_cf776244b01436d8ca5cc762848" FOREIGN KEY ("framingId") REFERENCES public.callout_framing(id) ON DELETE SET NULL;


--
-- Name: classification_entry FK_classification_entry_spaceAboutId; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.classification_entry
    ADD CONSTRAINT "FK_classification_entry_spaceAboutId" FOREIGN KEY ("spaceAboutId") REFERENCES public.space_about(id) ON DELETE CASCADE;


--
-- Name: conversation FK_conversation_storageAggregatorId; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.conversation
    ADD CONSTRAINT "FK_conversation_storageAggregatorId" FOREIGN KEY ("storageAggregatorId") REFERENCES public.storage_aggregator(id) ON DELETE SET NULL;


--
-- Name: room FK_d1d94dd8e0c417b4188a05ccbca; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.room
    ADD CONSTRAINT "FK_d1d94dd8e0c417b4188a05ccbca" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: callout_contribution FK_d1e29afff9bc73a1e20e468e3fd; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_contribution
    ADD CONSTRAINT "FK_d1e29afff9bc73a1e20e468e3fd" FOREIGN KEY ("memoId") REFERENCES public.memo(id) ON DELETE SET NULL;


--
-- Name: in_app_notification FK_d298041d567d984ed6c0667c814; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.in_app_notification
    ADD CONSTRAINT "FK_d298041d567d984ed6c0667c814" FOREIGN KEY ("userID") REFERENCES public."user"(id) ON DELETE CASCADE;


--
-- Name: whiteboard FK_d3b86160bb7d704212382b0ca44; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.whiteboard
    ADD CONSTRAINT "FK_d3b86160bb7d704212382b0ca44" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: file FK_d9e2dfcccf59233c17cc6bc6418; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.file
    ADD CONSTRAINT "FK_d9e2dfcccf59233c17cc6bc6418" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: callout_framing FK_dbd3481be6d2fe514a7dbc158d3; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_framing
    ADD CONSTRAINT "FK_dbd3481be6d2fe514a7dbc158d3" FOREIGN KEY ("collaboraDocumentId") REFERENCES public.collabora_document(id) ON DELETE SET NULL;


--
-- Name: template FK_dc4f33c8d24ef7a8af59aafc8b3; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template
    ADD CONSTRAINT "FK_dc4f33c8d24ef7a8af59aafc8b3" FOREIGN KEY ("contentSpaceId") REFERENCES public.template_content_space(id) ON DELETE SET NULL;


--
-- Name: platform FK_dd88d373c64b04e24705d575c99; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform
    ADD CONSTRAINT "FK_dd88d373c64b04e24705d575c99" FOREIGN KEY ("forumId") REFERENCES public.forum(id) ON DELETE SET NULL;


--
-- Name: space FK_dea52ce918df6950019678fa355; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space
    ADD CONSTRAINT "FK_dea52ce918df6950019678fa355" FOREIGN KEY ("templatesManagerId") REFERENCES public.templates_manager(id) ON DELETE SET NULL;


--
-- Name: device_push_token FK_device_push_token_userId; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.device_push_token
    ADD CONSTRAINT "FK_device_push_token_userId" FOREIGN KEY ("userId") REFERENCES public."user"(id) ON DELETE CASCADE;


--
-- Name: callout_contribution FK_dfa86c46f509a61c6510536cd9a; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_contribution
    ADD CONSTRAINT "FK_dfa86c46f509a61c6510536cd9a" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: media_gallery FK_e0ee9bf6142bc19e9eff2638245; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.media_gallery
    ADD CONSTRAINT "FK_e0ee9bf6142bc19e9eff2638245" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: user_group FK_e8e32f1e59c349b406a4752e545; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.user_group
    ADD CONSTRAINT "FK_e8e32f1e59c349b406a4752e545" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: space FK_ea06eb8894469a0f262d929bf06; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space
    ADD CONSTRAINT "FK_ea06eb8894469a0f262d929bf06" FOREIGN KEY ("collaborationId") REFERENCES public.collaboration(id) ON DELETE SET NULL;


--
-- Name: templates_set FK_eb0176ef4b98c143322aa6f8090; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.templates_set
    ADD CONSTRAINT "FK_eb0176ef4b98c143322aa6f8090" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: tagset FK_eb59b98ee6ef26c993d0d75c83c; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.tagset
    ADD CONSTRAINT "FK_eb59b98ee6ef26c993d0d75c83c" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: communication FK_eb99e588873c788a68a035478ab; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.communication
    ADD CONSTRAINT "FK_eb99e588873c788a68a035478ab" FOREIGN KEY ("updatesId") REFERENCES public.room(id) ON DELETE SET NULL;


--
-- Name: template FK_eedeae5e63f9a9c3a0161541e98; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template
    ADD CONSTRAINT "FK_eedeae5e63f9a9c3a0161541e98" FOREIGN KEY ("communityGuidelinesId") REFERENCES public.community_guidelines(id) ON DELETE SET NULL;


--
-- Name: space FK_ef1ff4ac7f613cc0677e2295b30; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.space
    ADD CONSTRAINT "FK_ef1ff4ac7f613cc0677e2295b30" FOREIGN KEY ("parentSpaceId") REFERENCES public.space(id);


--
-- Name: template FK_f09090a77e07377eefb3f731d9f; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template
    ADD CONSTRAINT "FK_f09090a77e07377eefb3f731d9f" FOREIGN KEY ("whiteboardId") REFERENCES public.whiteboard(id) ON DELETE SET NULL;


--
-- Name: storage_bucket FK_f2f48b57269987b13b415a00587; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_bucket
    ADD CONSTRAINT "FK_f2f48b57269987b13b415a00587" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: storage_aggregator FK_f3b4d59c0b805c9c1ecb0070e16; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.storage_aggregator
    ADD CONSTRAINT "FK_f3b4d59c0b805c9c1ecb0070e16" FOREIGN KEY ("authorizationId") REFERENCES public.authorization_policy(id) ON DELETE SET NULL;


--
-- Name: credential FK_f4a4d364457d7cb4c31a0a64b58; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.credential
    ADD CONSTRAINT "FK_f4a4d364457d7cb4c31a0a64b58" FOREIGN KEY ("actorId") REFERENCES public.actor(id) ON DELETE CASCADE;


--
-- Name: platform FK_f516dd9a46616999c7e9a6adc15; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.platform
    ADD CONSTRAINT "FK_f516dd9a46616999c7e9a6adc15" FOREIGN KEY ("storageAggregatorId") REFERENCES public.storage_aggregator(id) ON DELETE SET NULL;


--
-- Name: callout_framing FK_f53e2d266432e58e538a366705d; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.callout_framing
    ADD CONSTRAINT "FK_f53e2d266432e58e538a366705d" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE SET NULL;


--
-- Name: template FK_f58c3b144b6e010969e199beeff; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.template
    ADD CONSTRAINT "FK_f58c3b144b6e010969e199beeff" FOREIGN KEY ("profileId") REFERENCES public.profile(id) ON DELETE SET NULL;


--
-- Name: collaboration FK_f67a2d25c945269d602c182fbc0; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.collaboration
    ADD CONSTRAINT "FK_f67a2d25c945269d602c182fbc0" FOREIGN KEY ("timelineId") REFERENCES public.timeline(id) ON DELETE SET NULL;


--
-- Name: visual FK_f7d0fd686fb8aec91868c548f62; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.visual
    ADD CONSTRAINT "FK_f7d0fd686fb8aec91868c548f62" FOREIGN KEY ("mediaGalleryId") REFERENCES public.media_gallery(id) ON DELETE CASCADE;


--
-- Name: application_questions FK_fe50118fd82e7fe2f74f986a195; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.application_questions
    ADD CONSTRAINT "FK_fe50118fd82e7fe2f74f986a195" FOREIGN KEY ("nvpId") REFERENCES public.nvp(id) ON UPDATE CASCADE ON DELETE CASCADE;


--
-- Name: conversation FK_fe76e70092cef47ef585bc15567; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.conversation
    ADD CONSTRAINT "FK_fe76e70092cef47ef585bc15567" FOREIGN KEY ("messagingId") REFERENCES public.messaging(id) ON DELETE CASCADE;


--
-- Name: reaction FK_reaction_createdBy_user; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.reaction
    ADD CONSTRAINT "FK_reaction_createdBy_user" FOREIGN KEY ("createdBy") REFERENCES public."user"(id) ON DELETE CASCADE;


--
-- Name: signing_attempt FK_signing_attempt_memoId; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.signing_attempt
    ADD CONSTRAINT "FK_signing_attempt_memoId" FOREIGN KEY ("memoId") REFERENCES public.memo(id) ON DELETE CASCADE;


--
-- Name: signing_attempt FK_signing_attempt_signedDocumentId; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.signing_attempt
    ADD CONSTRAINT "FK_signing_attempt_signedDocumentId" FOREIGN KEY ("signedDocumentId") REFERENCES public.file(id) ON DELETE RESTRICT;


--
-- Name: signing_attempt FK_signing_attempt_snapshotDocumentId; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.signing_attempt
    ADD CONSTRAINT "FK_signing_attempt_snapshotDocumentId" FOREIGN KEY ("snapshotDocumentId") REFERENCES public.file(id) ON DELETE RESTRICT;


--
-- Name: virtual_assistant FK_virtual_assistant_actor_id; Type: FK CONSTRAINT; Schema: public; Owner: -
--

ALTER TABLE ONLY public.virtual_assistant
    ADD CONSTRAINT "FK_virtual_assistant_actor_id" FOREIGN KEY (id) REFERENCES public.actor(id) ON DELETE CASCADE;


--
-- PostgreSQL database dump complete
--


