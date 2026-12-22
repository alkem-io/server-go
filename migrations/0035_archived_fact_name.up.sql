-- A forum category's archived state is a fact: archived categories also refuse new discussions (alkem-io/server-go#370),
-- so the value is one the rules read, and such values are entity_fact rows. A new enum label is first used by a later
-- version, so this one only adds the name; 0036 declares and writes the fact.
ALTER TYPE public.authz_fact_name ADD VALUE 'archived';
