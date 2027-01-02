-- alkem-io/server-go#237: the library lists promoted packs first and reads them from this index, never every pack. Plain index build.
CREATE INDEX idx_entity_fact_promoted ON public.entity_fact(entity_type, entity_id) WHERE fact_id = 'promote' AND (value).boolean_value;
