-- Record access changes for subscribers that recheck an actor or a subtree.
INSERT INTO public.attribute_type
 (namespace, name, kind, allowed_entity_types, value_schema, governs, options)
VALUES
 ('access', 'changed.v1', 'outbox', '{}', '{"type":"object","required":["scope"],"properties":{"scope":{"enum":["actor","subtree"]}},"additionalProperties":false}', 'payload',
  '{"class":"fact","owner":"core","bindings":{},"publish_max_age_seconds":604800,"retention":{"published_max_age_seconds":604800},"producer":{"fact_fields":{}}}');
