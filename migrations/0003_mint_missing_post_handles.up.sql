-- Mint the handle of every post that has none (alkem-io/alkemio#2265). The legacy importer offered a handle only to
-- posts that carried a legacy one, and a form response carried none, so imported form responses had no handle and
-- their form's responses failed to load. Each handle is minted as the post factory mints it, from the post's
-- display name under its parent, one row at a time so siblings get -1, -2. The change time is kept.
DO $$
DECLARE r record;
BEGIN
  FOR r IN SELECT e.id,e.parent_id,p.display_name FROM entity e LEFT JOIN profile p ON p.entity_id=e.id
    WHERE e.entity_type='post' AND e.handle IS NULL ORDER BY e.parent_id,e.created_at,e.id
  LOOP
    UPDATE entity SET handle=public.mint_entity_handle('post',r.parent_id,r.display_name),updated_at=updated_at WHERE id=r.id;
  END LOOP;
END $$;
