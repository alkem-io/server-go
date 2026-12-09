-- Who may start a conversation is the authz fact contact, the one copy; legacy
-- allowOtherUsersToSendMessages true -> any_registered, false -> nobody, unset -> the fact type's default.
INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT "ID",'user','contact',CASE WHEN "Contact" THEN ROW('string',NULL,NULL,'any_registered')::authz_scalar
  WHEN NOT "Contact" THEN ROW('string',NULL,NULL,'nobody')::authz_scalar ELSE f.default_value END
 FROM import_users JOIN fact_type f ON (f.entity_type,f.fact_id)=('user','contact');
-- Preserve the distinct e-mail consent in its evaluator fact.
INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
 SELECT "ID",'user','email_contact',CASE WHEN "EmailContact" IS NULL THEN f.default_value
  ELSE ROW('boolean',"EmailContact",NULL,NULL)::authz_scalar END
 FROM import_users JOIN fact_type f ON (f.entity_type,f.fact_id)=('user','email_contact');
INSERT INTO entity_attribute(entity_id,attribute_type_id,value,updated_by)
 SELECT "ID",t.id,v.value,m.entity_id FROM import_users CROSS JOIN LATERAL (VALUES
 ('service_profile',to_jsonb("ServiceProfile")),
 ('user_settings',"Settings")
 ) v(name,value) JOIN attribute_type t ON t.namespace='core' AND t.name=v.name
 CROSS JOIN entity_marker m WHERE m.name='legacy-unrecorded-updater' AND v.value IS NOT NULL AND v.value<>'null'::jsonb;
-- The enabled assistant capabilities are the user's selection over core.assistant_capabilities.
CREATE TEMP TABLE import_user_capabilities ON COMMIT DROP AS
 SELECT u."ID",x.capability,x.position,c.id choice_id FROM import_users u
 CROSS JOIN LATERAL unnest(u."Capabilities") WITH ORDINALITY x(capability,position)
 LEFT JOIN (SELECT c.id,c.value FROM choice c JOIN choice_set s ON s.id=c.choice_set_id JOIN attribute_type t ON t.id=s.attribute_type_id
 WHERE t.namespace='core' AND t.name='assistant_capabilities') c ON c.value=x.capability;
INSERT INTO label(entity_id,value_id,sort_order) SELECT "ID",choice_id,position-1 FROM import_user_capabilities WHERE choice_id IS NOT NULL;
