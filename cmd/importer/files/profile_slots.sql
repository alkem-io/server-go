-- Profiles and content-room names have been installed by the final profile passes.
WITH visual AS (
 SELECT owner,jsonb_object_agg(slot,jsonb_build_object('file',file_id,'alt',alt)) slots
 FROM import_file_slots WHERE slot<>'preview' GROUP BY owner
)
UPDATE profile p SET avatar_file_id=(v.slots#>>'{avatar,file}')::uuid,avatar_alt=v.slots#>>'{avatar,alt}',
 banner_file_id=(v.slots#>>'{banner,file}')::uuid,banner_alt=v.slots#>>'{banner,alt}',
 banner_wide_file_id=(v.slots#>>'{banner_wide,file}')::uuid,banner_wide_alt=v.slots#>>'{banner_wide,alt}',
 card_file_id=(v.slots#>>'{card,file}')::uuid,card_alt=v.slots#>>'{card,alt}'
 FROM visual v WHERE p.entity_id=v.owner;
