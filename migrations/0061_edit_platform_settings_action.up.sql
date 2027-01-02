-- The platform admin spaces list shows a space's platform settings action (visibility, licence) to the holders of
-- ACCOUNT_LICENSE_MANAGE on that space, as legacy did (client spaceListMapper.ts canEditPlatformSettings, #188). It reads
-- that one privilege as its own read action instead of evaluating every privilege of every listed space. A new enum
-- label is first used by a later version, so this one only adds the name; 0062 declares the Space's can rule.
ALTER TYPE public.authz_read_action ADD VALUE 'editPlatformSettings';
