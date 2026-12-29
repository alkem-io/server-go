-- 034 T002: commit enum labels before binding the fields and authored board fact in the next version.
ALTER TYPE public.authz_fact_name ADD VALUE 'board_framing';
ALTER TYPE public.authz_read_field ADD VALUE 'allowedResponseTypes';
ALTER TYPE public.authz_read_field ADD VALUE 'framingKind';
ALTER TYPE public.authz_read_field ADD VALUE 'framing';
