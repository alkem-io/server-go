-- Link roles become readable fields; migration 0005 grants them on the space face.
ALTER TYPE public.authz_read_field ADD VALUE 'core.link_role.bsky';
ALTER TYPE public.authz_read_field ADD VALUE 'core.link_role.cta';
ALTER TYPE public.authz_read_field ADD VALUE 'core.link_role.github';
ALTER TYPE public.authz_read_field ADD VALUE 'core.link_role.guidelines';
ALTER TYPE public.authz_read_field ADD VALUE 'core.link_role.item';
ALTER TYPE public.authz_read_field ADD VALUE 'core.link_role.linkedin';
ALTER TYPE public.authz_read_field ADD VALUE 'core.link_role.reference';
ALTER TYPE public.authz_read_field ADD VALUE 'core.link_role.website';
