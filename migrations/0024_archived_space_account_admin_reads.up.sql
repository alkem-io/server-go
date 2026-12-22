-- A top-level Space's account admins keep reading its about and licence while it is archived, as before.
UPDATE public.grant_rule SET condition = 6 WHERE id IN (99, 100);
