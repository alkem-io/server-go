-- alkem-io/server-go#237: a list page reads its rows from the cursor in its own order and stops at the page, so a later page
-- costs what the first one does. Plain index builds, like every index migration here.
-- The Storage tab reads each bucket of its scope in upload order (the bucket lookups keep the same leading column).
DROP INDEX public.idx_file_bucket;
CREATE INDEX idx_file_bucket ON public.file(bucket_id, created_at, id);
-- The library and the platform admin list read packs or hubs newest first.
CREATE INDEX idx_entity_catalogue_created ON public.entity(entity_type, created_at, id)
  WHERE entity_type IN ('innovation_pack', 'innovation_hub');
-- An account's packs and each pack's or scope's templates, newest first.
CREATE INDEX idx_entity_library_child_created ON public.entity(parent_id, entity_type, created_at, id)
  WHERE entity_type IN ('innovation_pack', 'template');
-- Query.actors' directory, the room mention list and the admin actor list oldest first read one kind's actors in creation
-- order. Every row qualifies; the predicate is a condition only those walks state, so no other statement's plan takes
-- this index in place of its own (a whole kind read where a parent's children were asked).
CREATE INDEX idx_entity_actor_created ON public.entity(entity_type, created_at, id) WHERE created_at > '-infinity';
-- The admin actor list reads one kind's actors in handle order; every handled row qualifies, under the same rule.
CREATE INDEX idx_entity_actor_handle ON public.entity(entity_type, handle, id) WHERE handle > '';
-- requests(resource) reads a resource's membership requests newest first. Led by the kind, so the walk compares its
-- cursor behind the kind and the resource and only this index can start there.
CREATE INDEX idx_entity_request_created ON public.entity(entity_type, parent_id, created_at, id)
  WHERE entity_type = 'membership_request';
-- A notification preview reads an audience's actors one kind at a time in id order after its cursor, stopped at the span.
CREATE INDEX idx_entity_type_id ON public.entity(entity_type, id);
