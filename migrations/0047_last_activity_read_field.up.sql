-- Space.lastActivityAt becomes a readable field with its own label (#420); migration 0048 declares it on the space,
-- at activityScore's tier.
ALTER TYPE public.authz_read_field ADD VALUE 'lastActivityAt';
