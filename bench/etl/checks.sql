CREATE TABLE etl.check_result(name text PRIMARY KEY,passed boolean NOT NULL);
INSERT INTO etl.check_result VALUES
 ('required profiles complete',NOT EXISTS(SELECT 1 FROM entity e JOIN entity_type_config c USING(entity_type)
    WHERE c.requires_profile AND NOT EXISTS(SELECT 1 FROM profile p WHERE p.entity_id=e.id))),
 ('user spine complete',NOT EXISTS(SELECT 1 FROM entity e WHERE entity_type='user' AND NOT EXISTS(SELECT 1 FROM "user" u WHERE u.id=e.id))),
 ('post spine complete',NOT EXISTS(SELECT 1 FROM entity e WHERE entity_type='post' AND NOT EXISTS(SELECT 1 FROM post p WHERE p.id=e.id))),
 ('space spine complete',NOT EXISTS(SELECT 1 FROM entity e WHERE entity_type='space' AND NOT EXISTS(SELECT 1 FROM space p WHERE p.id=e.id))),
 ('room spine complete',NOT EXISTS(SELECT 1 FROM entity e WHERE entity_type='room' AND NOT EXISTS(SELECT 1 FROM room p WHERE p.id=e.id))),
 ('handle uniqueness',NOT EXISTS(SELECT entity_type,parent_id,handle FROM entity WHERE handle IS NOT NULL GROUP BY 1,2,3 HAVING count(*)>1) AND NOT EXISTS(SELECT handle FROM entity WHERE entity_type='virtual_contributor' AND handle IS NOT NULL GROUP BY handle HAVING count(*)>1)),
 ('all spaces have own bucket',NOT EXISTS(SELECT 1 FROM space s WHERE NOT EXISTS(SELECT 1 FROM storage_bucket b WHERE b.entity_id=s.id))),
 ('file reference bucket rule',NOT EXISTS(SELECT 1 FROM file f WHERE f.owner_entity_id IS NOT NULL AND f.bucket_id IS DISTINCT FROM entity_bucket(f.owner_entity_id))),
 ('credential allowed role',NOT EXISTS(SELECT 1 FROM credential c JOIN entity a ON a.id=c.actor_id JOIN entity e ON e.id=c.resource_id
    WHERE NOT EXISTS(SELECT 1 FROM credential_allowed_role r WHERE r.resource_type=e.entity_type AND r.role=c.role AND r.actor_type IN ('*',a.entity_type)))),
 ('preserved response UUIDs', (SELECT count(*) FROM etl.responses)=(SELECT count(*) FROM etl.responses s JOIN post p USING(id))),
 ('preserved room UUIDs', (SELECT count(*) FROM room)=(SELECT count(*) FROM room t JOIN legacy.room r USING(id))),
 ('no fake file hashes',NOT EXISTS(SELECT 1 FROM blob)),
 ('partial rooms produce no provisioning command',NOT EXISTS(SELECT 1 FROM outbox)),
 ('real role grants imported',EXISTS(SELECT 1 FROM credential c JOIN legacy.credential s USING(id))),
 ('source self-owner identities preserved',NOT EXISTS(SELECT 1 FROM legacy.credential s WHERE s.type='user-self'
    AND s."actorId"::text=s."resourceID" AND NOT EXISTS(SELECT 1 FROM credential c WHERE c.id=s.id
      AND c.actor_id=s."actorId" AND c.resource_id=s."actorId" AND c.role='owner'))),
 ('permanent parent account owners',NOT EXISTS(SELECT 1 FROM account a JOIN entity e USING(id)
    WHERE NOT EXISTS(SELECT 1 FROM credential c WHERE c.actor_id=e.parent_id AND c.resource_id=a.id
      AND c.role='owner' AND c.expires_at IS NULL))),
 ('permanent account plans',NOT EXISTS(SELECT 1 FROM account a WHERE NOT EXISTS(
    SELECT 1 FROM plan_assignment pa JOIN license_plan p ON p.id=pa.plan_id WHERE pa.target_entity_id=a.id
      AND pa.expires_at IS NULL AND p.scope='account' AND p.enabled))),
 ('source space status preserved',NOT EXISTS(SELECT 1 FROM legacy.space s JOIN public.space t USING(id) WHERE t.status<>s.visibility)),
 ('audience grants exactly imported', (SELECT count(*) FROM etl.audiences)=(SELECT count(*) FROM credential c
    JOIN etl.audiences a ON a.resource_id=c.resource_id AND a.actor_id=c.actor_id AND a.role=c.role)),
 ('no local subspace audience grant',NOT EXISTS(SELECT 1 FROM credential c JOIN entity a ON a.id=c.actor_id
    JOIN legacy.space s ON s.id=c.resource_id WHERE a.entity_type='audience' AND s.level>0)),
 ('private roots never grant anonymous content read',NOT EXISTS(SELECT 1 FROM legacy.space s WHERE s.level=0
    AND s.settings::jsonb#>>'{privacy,mode}'='private'
    AND has_privilege('00000000-0000-0000-0000-000000000008',s.id,'READ'))),
 ('explicit legacy about read preserved',NOT EXISTS(SELECT 1 FROM etl.audiences a WHERE a.role='meta-viewer'
    AND NOT has_privilege(a.actor_id,a.resource_id,'READ_META'))),
 ('supplied Kratos links exact',NOT EXISTS(SELECT 1 FROM etl.identities i LEFT JOIN public.identity_binding b ON b.actor_id=i.user_id AND b.provider='kratos' AND b.state='bound'
    WHERE b.external_id IS DISTINCT FROM i.kratos_identity_id::text)),
 ('flow stage crosswalk complete',(SELECT count(*) FROM post WHERE stage_id IS NOT NULL)=(SELECT count(*) FROM etl.stages));

-- Synthetic probes roll back their changes. They are not observations of the dump.
DO $$ DECLARE rejected boolean := false; original_id uuid; unsupported jsonb; BEGIN
  SELECT e.id INTO original_id FROM entity e WHERE e.entity_type='user' LIMIT 1;
  BEGIN
    INSERT INTO entity(id,entity_type,parent_id,handle)
    SELECT uuidv7(),'organization',platform_id(),handle FROM entity WHERE id=original_id;
  EXCEPTION WHEN unique_violation OR SQLSTATE 'AKN01' OR SQLSTATE 'AKN02' THEN rejected:=true;
  END;
  INSERT INTO etl.check_result VALUES('synthetic user-org same spelling allowed',NOT rejected);
  rejected:=false;
  BEGIN
    INSERT INTO entity(id,entity_type,parent_id,handle)
    SELECT uuidv7(),'space',platform_id(),handle FROM entity WHERE id=original_id;
  EXCEPTION WHEN unique_violation OR SQLSTATE 'AKN01' OR SQLSTATE 'AKN02' THEN rejected:=true;
  END;
  INSERT INTO etl.check_result VALUES('synthetic user-space same spelling allowed',NOT rejected);
  rejected:=false;
  BEGIN
    PERFORM etl.response_kind('{"contribution":{"allowedTypes":["post","link"],"enabled":true}}');
  EXCEPTION WHEN invalid_parameter_value THEN rejected:=true;
  END;
  INSERT INTO etl.check_result VALUES('synthetic multi-kind response rejected',rejected);
  rejected:=false;
  BEGIN
    PERFORM etl.space_settings(uuidv7(),'{"unknown":true}');
  EXCEPTION WHEN invalid_parameter_value THEN rejected:=true;
  END;
  INSERT INTO etl.check_result VALUES('synthetic unknown legacy setting rejected',rejected);
  rejected:=false;
  BEGIN
    PERFORM etl.space_settings(uuidv7(),'{"privacy":{"mode":"unknown"}}');
  EXCEPTION WHEN invalid_parameter_value THEN rejected:=true;
  END;
  INSERT INTO etl.check_result VALUES('synthetic unknown legacy privacy rejected',rejected);
  FOR unsupported IN SELECT value FROM jsonb_array_elements(
    '[["whiteboard"],["memo"],["collabora_document"],["whiteboard","memo"]]'::jsonb)
  LOOP
    rejected:=false;
    BEGIN
      PERFORM etl.response_kind(jsonb_build_object('contribution',jsonb_build_object('allowedTypes',unsupported)));
    EXCEPTION WHEN invalid_parameter_value THEN rejected:=true;
    END;
    INSERT INTO etl.check_result VALUES('synthetic unsupported document policy rejected '||unsupported::text,rejected);
  END LOOP;
END $$;
SELECT name||': '||CASE WHEN passed THEN 'PASS' ELSE 'FAIL' END FROM etl.check_result ORDER BY name;
-- A failing invariant is a dry-run finding, never silently repaired by disabling a guard.
