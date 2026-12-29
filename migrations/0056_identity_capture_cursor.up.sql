-- alkem-io/server-go#395 (the user, 2026-12-29): the security notice for a second-factor change is told from the capture
-- notices that recorded the change, one Kratos transaction at a time, so a factor added and removed again before Core
-- catches up tells both. The binding keeps the last notice it told, compared and advanced with its methods, so a notice
-- that two Core replicas read, or one read again after a failed acknowledgement, is told once.
ALTER TABLE public.identity_binding ADD COLUMN capture_cursor bigint;
