CREATE TEMP TABLE import_post_kinds(payload jsonb NOT NULL) ON COMMIT DROP;
INSERT INTO import_post_kinds VALUES($1::jsonb);
