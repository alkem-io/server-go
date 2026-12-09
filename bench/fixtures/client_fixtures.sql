-- Client-validation fixture: packs, templates, homepage.
--
-- Opt-in, synthetic rows for exercising the v2 library / pack profile / resolve /
-- dashboard surfaces against a seeded stack. NOT part of poc-seed: poc-seed is a
-- legacy-fidelity import whose checks compare against the source; these rows are
-- synthetic and must never be counted as imported data.
--
-- Run:  make poc-fixtures            (after poc-seed; uses the pinned bench actor A)
--       psql ... -f bench/fixtures/client_fixtures.sql
--
-- Contract:
--   * idempotent: fixed handles under the `fx-` prefix; a re-run is a no-op.
--     A partial failure rolls back the whole transaction, so a retry is clean.
--   * every row goes through the same creators the app uses:
--     create_space_graph / create_entity_with_profile, then ordinary profile,
--     space, template, choice set and label writes. Triggers stay enabled.
--   * authorization is the declared audience mechanism, not invented privilege
--     rows: the listed pack gets the two audience reader credentials (anonymous
--     viewer + registered-viewer) that PUBLIC means today (audience rows
--     are the current mechanism; there is no factory for them yet). One
--     non-owner account admin is a SYNTHETIC fixture user created with
--     create_user_graph (or an explicit fx.account_admin override), granted the
--     account 'admin' role through the ordinary credential row, so
--     SpaceCan.update is exercised for a non-owner. No seeded/imported actor is
--     ever promoted, and no credential is written for the unlisted pack or
--     homepage.
--   * no file/blob rows and no visuals: avatars/cards stay null until the file
--     engine lands on develop.
--   * labels and ids only in output; no names, emails or other personal values.
--
-- Parameters (set on the same connection before running, optional):
--   SELECT set_config('fx.prefix', 'fxt-<run>', false); -- handle prefix (default: fx; tests isolate with it)
--   SELECT set_config('fx.user_a', '<uuid>', false);  -- hosts P2 + H1 (default: bench actor A)
--   SELECT set_config('fx.user_b', '<uuid>', false);  -- unrelated reader
--   SELECT set_config('fx.org',    '<uuid>', false);  -- hosts P1 (default: the single organization)
--   SELECT set_config('fx.account_admin', '<uuid>', false); -- optional override; default is a synthetic fx-account-admin user
--
-- Entities (labels used by the client validation run):
--   P1 listed pack (ORG account)       T01..T12 templates, 2 per kind
--   P2 unlisted pack (A account)       T13 one POST template
--   H1 homepage (A account, subdomain matches no served host)

BEGIN;

CREATE OR REPLACE FUNCTION pg_temp.fx_tags(p_entity uuid, p_values text[]) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE v_choice_set uuid;
BEGIN
  IF p_values IS NULL OR cardinality(p_values) = 0 THEN RETURN; END IF;
  SELECT v.id INTO v_choice_set
    FROM choice_set v JOIN attribute_type a ON a.id = v.attribute_type_id
   WHERE a.namespace = 'core' AND a.name = 'tags' AND v.owner_entity_id = p_entity;
  IF v_choice_set IS NULL THEN
    INSERT INTO choice_set(attribute_type_id, owner_entity_id, name)
      SELECT id, p_entity, 'default' FROM attribute_type WHERE namespace = 'core' AND name = 'tags'
      RETURNING id INTO v_choice_set;
  END IF;
  INSERT INTO choice(choice_set_id, value, sort_order)
    SELECT v_choice_set, value, ordinality - 1 FROM unnest(p_values) WITH ORDINALITY AS t(value, ordinality)
    ON CONFLICT (choice_set_id, value) DO NOTHING;
  INSERT INTO label(entity_id, value_id)
    SELECT p_entity, id FROM choice WHERE choice_set_id = v_choice_set
    ON CONFLICT DO NOTHING;
END $$;

CREATE OR REPLACE FUNCTION pg_temp.fx_space(p_handle text, p_display text, p_account uuid, p_kind text) RETURNS uuid
LANGUAGE plpgsql AS $$
DECLARE v_id uuid;
BEGIN
  SELECT id INTO v_id FROM entity
   WHERE entity_type = 'space' AND handle = p_handle
     AND parent_id = platform_id();
  IF v_id IS NOT NULL THEN RETURN v_id; END IF;
  RETURN create_space_graph(platform_id(), p_handle, p_display, p_account, p_kind, NULL);
END $$;

CREATE OR REPLACE FUNCTION pg_temp.fx_template(p_pack uuid, p_handle text, p_display text, p_description text, p_kind text, p_tags text[]) RETURNS uuid
LANGUAGE plpgsql AS $$
DECLARE v_id uuid;
BEGIN
  SELECT id INTO v_id FROM entity WHERE entity_type = 'template' AND handle = p_handle AND parent_id = p_pack;
  IF v_id IS NOT NULL THEN RETURN v_id; END IF;
  v_id := create_entity_with_profile('template', p_pack, p_handle, p_display, NULL, p_description, NULL);
  INSERT INTO template(id, kind, settings) VALUES (v_id, p_kind, '{"level":1}'::jsonb);
  PERFORM pg_temp.fx_tags(v_id, p_tags);
  RETURN v_id;
END $$;

DO $$
DECLARE
  v_org uuid;
  v_org_account uuid;
  v_a uuid;
  v_a_account uuid;
  v_b uuid;
  v_admin uuid;
  v_p1 uuid;
  v_p2 uuid;
  v_h1 uuid;
  v_prefix text := COALESCE(NULLIF(current_setting('fx.prefix', true), ''), 'fx');
  v_types text[] := ARRAY['space','space','post','post','document','document','guidelines','guidelines','response_default','response_default','classification','classification'];
  v_tags text[] := ARRAY['fx-alpha','fx-beta'];
  v_i integer;
  v_kind text;
  v_handle text;
  v_display text;
  v_description text;
  v_template uuid;
BEGIN
  -- ORG: the single seeded organization (P1 host); fx.org overrides for tests.
  v_org := NULLIF(current_setting('fx.org', true), '')::uuid;
  IF v_org IS NULL THEN
    IF (SELECT count(*) FROM organization) <> 1 THEN
      RAISE EXCEPTION 'fixture requires exactly one seeded organization, found %; set fx.org', (SELECT count(*) FROM organization);
    END IF;
    SELECT id INTO v_org FROM organization;
  END IF;
  SELECT ac.id INTO v_org_account
    FROM entity ac
   WHERE ac.parent_id = v_org AND ac.entity_type = 'account';
  IF v_org_account IS NULL THEN
    RAISE EXCEPTION 'fixture organization % has no account', v_org;
  END IF;

  -- A: the bench actor by default; hosts P2 and H1.
  v_a := NULLIF(current_setting('fx.user_a', true), '')::uuid;
  IF v_a IS NULL THEN v_a := 'dddedfb5-bebd-4328-9032-be504fa48e1d'; END IF;
  SELECT ac.id INTO v_a_account
    FROM entity e JOIN entity ac ON ac.parent_id = e.id AND ac.entity_type = 'account'
   WHERE e.id = v_a AND e.entity_type = 'user';
  IF v_a_account IS NULL THEN
    RAISE EXCEPTION 'fixture user A % has no user+account; seed it or set fx.user_a', v_a;
  END IF;

  -- B: unrelated seeded reader. No fixture row is ever granted to B.
  v_b := NULLIF(current_setting('fx.user_b', true), '')::uuid;
  IF v_b IS NULL THEN
    SELECT e.id INTO v_b
      FROM entity e
      JOIN entity ac ON ac.parent_id = e.id AND ac.entity_type = 'account'
     WHERE e.entity_type = 'user' AND e.id <> v_a
       AND NOT EXISTS (SELECT 1 FROM credential c WHERE c.actor_id = e.id AND c.resource_id = v_org)
     ORDER BY e.id
     LIMIT 1;
  END IF;
  IF v_b IS NULL OR NOT EXISTS (SELECT 1 FROM entity WHERE id = v_b AND entity_type = 'user') THEN
    RAISE EXCEPTION 'fixture user B % not found; seed it or set fx.user_b', v_b;
  END IF;

  -- C: non-owner account admin. A synthetic fixture user by default (never a
  -- seeded/imported actor); fx.account_admin overrides only when the caller
  -- explicitly chooses one. Granted through the ordinary credential row
  -- (triggers stay enabled); never an owner, never promoted to owner.
  v_admin := NULLIF(current_setting('fx.account_admin', true), '')::uuid;
  IF v_admin IS NULL THEN
    SELECT id INTO v_admin
      FROM entity
     WHERE entity_type = 'user' AND handle = v_prefix || '-account-admin'
       AND parent_id = platform_id();
    IF v_admin IS NULL THEN
      v_admin := ((create_user_graph(
        v_prefix || '-account-admin',
        v_prefix || '-account-admin@example.test',
        'Fixture', 'Account Admin', 'Fixture account admin')) ->> 'user_id')::uuid;
    END IF;
  END IF;
  IF v_admin IS NULL OR NOT EXISTS (SELECT 1 FROM entity WHERE id = v_admin AND entity_type = 'user') THEN
    RAISE EXCEPTION 'fixture account admin % not found; seed it or set fx.account_admin', v_admin;
  END IF;
  INSERT INTO credential(actor_id, resource_id, role) VALUES
    (v_admin, v_org_account, 'admin'),
    (v_admin, v_a_account, 'admin')
    ON CONFLICT DO NOTHING;

  -- P1: the listed pack, hosted by ORG's account, PUBLIC audience.
  v_p1 := pg_temp.fx_space(v_prefix || '-pack-listed', 'Fixture listed pack', v_org_account, 'pack');
  UPDATE profile SET tagline = 'Fixture pack tagline', description = 'Fixture listed pack for v2 client validation'
   WHERE entity_id = v_p1 AND (tagline IS DISTINCT FROM 'Fixture pack tagline' OR description IS DISTINCT FROM 'Fixture listed pack for v2 client validation');
  UPDATE space SET listed = true WHERE id = v_p1 AND NOT listed;
  PERFORM pg_temp.fx_tags(v_p1, v_tags);
  -- PUBLIC means the two declared audience reader rows (anonymous + registered),
  -- exactly the shape the ETL maps for a legacy public root (mapping.sql, etl.audiences).
  INSERT INTO credential(actor_id, resource_id, role) VALUES
    ('00000000-0000-0000-0000-000000000008', v_p1, 'viewer'),
    ('00000000-0000-0000-0000-000000000009', v_p1, 'registered-viewer')
    ON CONFLICT DO NOTHING;

  -- T01..T12: two per template kind, scoped to P1.
  FOR v_i IN 1..12 LOOP
    v_kind := v_types[v_i];
    v_handle := v_prefix || '-t' || lpad(v_i::text, 2, '0');
    v_display := 'Fixture template ' || lpad(v_i::text, 2, '0') || ' ' || v_kind;
    IF v_i = 3 THEN v_display := v_display || ' fxneedle'; END IF;
    -- exactly one template has a null description; the rest carry one.
    v_description := CASE WHEN v_i = 12 THEN NULL ELSE 'Fixture ' || v_kind || ' template ' || lpad(v_i::text, 2, '0') END;
    v_template := pg_temp.fx_template(v_p1, v_handle, v_display, v_description, v_kind,
      CASE WHEN v_i <= 6 THEN v_tags ELSE NULL END);
    IF v_i = 12 THEN
      -- empty tags on at least one template (T12 above already has none).
      NULL;
    END IF;
  END LOOP;

  -- P2: unlisted pack hosted by A's own account, RESTRICTED audience.
  v_p2 := pg_temp.fx_space(v_prefix || '-pack-unlisted', 'Fixture unlisted pack', v_a_account, 'pack');
  UPDATE profile SET tagline = 'Fixture unlisted tagline', description = 'Fixture unlisted pack for v2 client validation'
   WHERE entity_id = v_p2 AND (tagline IS DISTINCT FROM 'Fixture unlisted tagline' OR description IS DISTINCT FROM 'Fixture unlisted pack for v2 client validation');
  UPDATE space SET listed = false WHERE id = v_p2 AND listed;
  PERFORM pg_temp.fx_template(v_p2, v_prefix || '-t13', 'Fixture template 13 post', 'Fixture unlisted POST template', 'post', v_tags);

  -- H1: homepage hosted by A's account; subdomain matches no served host.
  v_h1 := pg_temp.fx_space(v_prefix || '-home', 'Fixture homepage', v_a_account, 'homepage');
  UPDATE space SET listed = false, subdomain = v_prefix || '.invalid'
   WHERE id = v_h1 AND (listed IS DISTINCT FROM false OR subdomain IS DISTINCT FROM v_prefix || '.invalid');
  UPDATE profile SET tagline = 'Fixture homepage tagline', description = 'Fixture homepage for v2 client validation'
   WHERE entity_id = v_h1 AND (tagline IS DISTINCT FROM 'Fixture homepage tagline' OR description IS DISTINCT FROM 'Fixture homepage for v2 client validation');

  RAISE NOTICE 'fixture: org=% P1=% P2=% H1=% A=% B=% admin=%', v_org, v_p1, v_p2, v_h1, v_a, v_b, v_admin;
END $$;

COMMIT;

-- Run receipt: labels and ids only.
SELECT jsonb_build_object(
  'P1', (SELECT id FROM entity WHERE entity_type = 'space'
           AND handle = COALESCE(NULLIF(current_setting('fx.prefix', true), ''), 'fx') || '-pack-listed'
           AND parent_id = platform_id()),
  'P2', (SELECT id FROM entity WHERE entity_type = 'space'
           AND handle = COALESCE(NULLIF(current_setting('fx.prefix', true), ''), 'fx') || '-pack-unlisted'
           AND parent_id = platform_id()),
  'H1', (SELECT id FROM entity WHERE entity_type = 'space'
           AND handle = COALESCE(NULLIF(current_setting('fx.prefix', true), ''), 'fx') || '-home'
           AND parent_id = platform_id()),
  'templates', (SELECT count(*) FROM entity WHERE entity_type = 'template'
                  AND handle LIKE COALESCE(NULLIF(current_setting('fx.prefix', true), ''), 'fx') || '-t%'),
  'p1_tags', (SELECT count(*) FROM label l JOIN entity e ON e.id = l.entity_id
                WHERE e.handle = COALESCE(NULLIF(current_setting('fx.prefix', true), ''), 'fx') || '-pack-listed')
) AS fixture_receipt;
