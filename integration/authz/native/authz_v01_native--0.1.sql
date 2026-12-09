SET LOCAL check_function_bodies = on;
DO $$ BEGIN
  IF current_setting('server_version_num')::integer <> 180006 THEN
    RAISE EXCEPTION 'authz v0.1 requires PostgreSQL 18.6' USING ERRCODE='0A000';
  END IF;
END $$;

CREATE FUNCTION public.authz_native_check(public.authz_subject,public.authz_demand[],boolean)
RETURNS SETOF public.authz_decision
AS 'MODULE_PATHNAME','authz_native_check'
LANGUAGE c STABLE PARALLEL UNSAFE CALLED ON NULL INPUT;
REVOKE ALL ON FUNCTION public.authz_native_check(public.authz_subject,public.authz_demand[],boolean) FROM PUBLIC;

CREATE FUNCTION public.authz_native_stats()
RETURNS TABLE(input text,scans bigint,rows_read bigint,call_ms double precision)
AS 'MODULE_PATHNAME','authz_native_stats'
LANGUAGE c VOLATILE PARALLEL UNSAFE;
REVOKE ALL ON FUNCTION public.authz_native_stats() FROM PUBLIC;


CREATE FUNCTION public.authz_native_carrier(uuid)
RETURNS public.authz_carrier AS 'MODULE_PATHNAME','authz_native_carrier'
LANGUAGE c STABLE PARALLEL UNSAFE STRICT;
REVOKE ALL ON FUNCTION public.authz_native_carrier(uuid) FROM PUBLIC;

-- The application's one holders entry: it checks the caller's
-- bound acting identity itself; EXECUTE stays with the owner, the application role. It refuses (0A000) what would be
-- every actor of a kind or would read an actor's credentials outside the target's chain: the audience class, a reached
-- criterion that names no entity (identity "any actor of a type"), and a path with a forward credential step (today
-- READ_USER_PII through member_space and associate_org on a user). With candidates the answer is bounded: only those
-- actors, each acting as itself, so none of the three is refused; a candidate that is not a live actor is absent.
-- One frame serves the target set. An empty set and unknown targets contribute no rows.
CREATE FUNCTION public.authz_holders(uuid[],public.authz_privilege[],public.authz_subject_match[],candidates uuid[] DEFAULT NULL)
RETURNS TABLE(target uuid,actor uuid,privilege public.authz_privilege)
AS 'MODULE_PATHNAME','authz_holders'
LANGUAGE c STABLE PARALLEL UNSAFE CALLED ON NULL INPUT;
REVOKE ALL ON FUNCTION public.authz_holders(uuid[],public.authz_privilege[],public.authz_subject_match[],uuid[]) FROM PUBLIC;

-- The authorized subtree: one call returns one page of root's subtree for the caller's bound acting identity,
-- ids and verdicts only,
-- with the walker's 13 arguments and 9 columns plus p_anonymous and anonymous_allowed. The core bounds the page (p_batch
-- faces) and the walk (7 x p_batch visits).
CREATE FUNCTION public.authz_subtree_batch(p_root uuid,p_require_root boolean,p_max_depth integer,p_include_root boolean,
 p_types public.authz_entity_type[],p_privileges public.authz_privilege[],p_after uuid,p_resume boolean,p_batch integer,
 p_stop_at public.authz_entity_type[] DEFAULT '{}',p_kinds public.authz_entity_kind[] DEFAULT NULL,
 p_kind_types public.authz_entity_type[] DEFAULT NULL,p_welcome_only boolean DEFAULT false,p_anonymous boolean DEFAULT false)
RETURNS TABLE(rank bigint,id uuid,depth integer,parent_id uuid,privileges public.authz_privilege[],cursor_valid boolean,
 visited integer,resume_after uuid,ended boolean,anonymous_allowed public.authz_privilege[])
AS 'MODULE_PATHNAME','authz_subtree_batch'
LANGUAGE c STABLE PARALLEL UNSAFE CALLED ON NULL INPUT;
REVOKE ALL ON FUNCTION public.authz_subtree_batch(uuid,boolean,integer,boolean,public.authz_entity_type[],
 public.authz_privilege[],uuid,boolean,integer,public.authz_entity_type[],public.authz_entity_kind[],public.authz_entity_type[],
 boolean,boolean) FROM PUBLIC;
