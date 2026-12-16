-- Classifications become a readable field; migration 0010 grants them on the space face.
ALTER TYPE public.authz_read_field ADD VALUE 'core.classification';
