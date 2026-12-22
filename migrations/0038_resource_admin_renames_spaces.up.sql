-- The Platform Resource Admin changes a live space's handle. updateSpace also asks UPDATE on the space, so the holder
-- renames only where another role gives UPDATE: Platform Support on a space that allows it, Content Full Access, or an
-- admin role on the space.
INSERT INTO public.grant_rule (id,target_type,target_kind,target_id,criterion,privilege,cascade,condition) VALUES
 (414,'space',DEFAULT,DEFAULT,6,'UPDATE_NAMEID','false',3);
