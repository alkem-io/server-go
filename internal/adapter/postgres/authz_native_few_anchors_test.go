package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/testkit"
)

func TestNativeFewCredentialAnchors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := testkit.RegistryDatabase(t)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()

	// The large target has 768 memberships. Only an invitee anchor whose liveness and path
	// conditions hold grants this synthetic account read, including through an acting principal.
	_, err = tx.Exec(ctx, `CREATE TEMP TABLE witness (name text PRIMARY KEY, id uuid NOT NULL);
INSERT INTO witness
SELECT name, uuidv7() AS id FROM unnest(ARRAY[
  'direct','zero','lent','eight','nine','target','origin_rejected','anchor_rejected','expired',
  'lender','unrelated_principal'
]) name;
CREATE TEMP TABLE anchors (n integer PRIMARY KEY, id uuid NOT NULL);
INSERT INTO anchors SELECT n, uuidv7() FROM generate_series(1,768) n;

SET LOCAL session_replication_role = replica;
INSERT INTO entity(id,entity_type,parent_id,created_by)
SELECT id,CASE WHEN name IN ('lender','unrelated_principal') THEN 'organization' ELSE 'user' END::authz_entity_type,
       platform_id(),platform_id() FROM witness
UNION ALL SELECT id,'space',platform_id(),platform_id() FROM anchors;
INSERT INTO "user"(id,first_name,last_name,email)
SELECT id,'Test','Anchor',name||'@example.test' FROM witness WHERE name NOT IN ('lender','unrelated_principal');
INSERT INTO organization(id)
SELECT id FROM witness WHERE name IN ('lender','unrelated_principal');
INSERT INTO credential(actor_id,resource_id,role,actor_type,resource_type,expires_at)
SELECT w.id,a.id,'member'::authz_credential_role,'user'::authz_entity_type,'space'::authz_entity_type,
       CASE WHEN w.name='expired' THEN now()-interval '1 day' END
FROM witness w JOIN anchors a ON
  w.name='target' OR (w.name IN ('origin_rejected','expired') AND a.n=1) OR (w.name='anchor_rejected' AND a.n=2)
UNION ALL
SELECT w.id,a.id,'invitee','user','space',NULL
FROM witness w JOIN anchors a ON (w.name='direct' AND a.n<=2) OR (w.name='eight' AND a.n<=8) OR (w.name='nine' AND a.n<=9)
UNION ALL
SELECT w.id,a.id,'invitee','organization','space',NULL FROM witness w,anchors a WHERE w.name='lender' AND a.n=1
UNION ALL
SELECT s.id,p.id,'admin','user','organization',NULL FROM witness s,witness p
WHERE (s.name,p.name) IN (('lent','lender'),('zero','unrelated_principal'));

INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
SELECT id,'user'::authz_entity_type,'email_contact'::authz_fact_name,ROW('boolean',true,NULL,NULL)::authz_scalar FROM witness
WHERE name IN ('target','anchor_rejected','expired')
UNION ALL
SELECT id,'space','allow_guests',ROW('boolean',true,NULL,NULL)::authz_scalar FROM anchors WHERE n=1;
INSERT INTO condition_group(id) VALUES (89028901),(89028902);
INSERT INTO predicate(id,group_id,node,fact,"values") VALUES
  (89028901,89028901,'self','email_contact',ARRAY[ROW('boolean',true,NULL,NULL)::authz_scalar]),
  (89028902,89028902,'self','allow_guests',ARRAY[ROW('boolean',true,NULL,NULL)::authz_scalar]);
UPDATE authz_path_step SET origin_condition=89028901,while_condition=89028902 WHERE relation='member_space';
INSERT INTO criterion(id,subject_match,relation,mode,edge,resource_type,view)
VALUES (89028901,'held','invitee','edge','member_space','space','direct');
INSERT INTO grant_rule(id,target_type,criterion,privilege,cascade)
VALUES (89028901,'user',89028901,'READ_ACTOR_ACCOUNT',false);
SET LOCAL session_replication_role = origin;`)
	require.NoError(t, err)

	const answer = `SELECT verdict.allowed
 FROM witness s,witness n,LATERAL authz_native_check(
  ROW(s.id,true,'{}'::authz_audience[],CASE $3::int
   WHEN 1 THEN ROW(false,'{READ_ACTOR_ACCOUNT}'::authz_privilege[],ARRAY[n.id],NULL)::authz_delegation_mask
   WHEN 2 THEN ROW(false,'{READ}'::authz_privilege[],ARRAY[n.id],NULL)::authz_delegation_mask
  END)::authz_subject,
  ARRAY[ROW(n.id,'READ_ACTOR_ACCOUNT')::authz_demand],$4) verdict
 WHERE s.name=$1 AND n.name=$2`

	for _, tc := range []struct {
		name, viewer, target string
		mask                 int
		allowed              bool
	}{
		{"direct", "direct", "target", 0, true},
		{"zero anchors", "zero", "target", 0, false},
		{"lent", "lent", "target", 0, true},
		{"expired step", "direct", "expired", 0, false},
		{"origin condition", "direct", "origin_rejected", 0, false},
		{"anchor condition", "direct", "anchor_rejected", 0, false},
		{"at cap", "eight", "target", 0, true},
		{"over cap", "nine", "target", 0, true},
		{"mask admits the pair", "direct", "target", 1, true},
		{"mask denies the privilege", "direct", "target", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var actual, forward bool
			var rows int64
			require.NoError(t, tx.QueryRow(ctx, answer, tc.viewer, tc.target, tc.mask, false).Scan(&actual))
			require.NoError(t, tx.QueryRow(ctx, `SELECT COALESCE(
 (SELECT rows_read FROM authz_native_stats() WHERE input='credential'),0)`).Scan(&rows))
			require.NoError(t, tx.QueryRow(ctx, answer, tc.viewer, tc.target, tc.mask, true).Scan(&forward))
			require.Equal(t, tc.allowed, actual)
			require.Equal(t, forward, actual, "proof mode keeps the forward path")
			if tc.target == "target" && tc.mask == 0 {
				if tc.viewer == "nine" {
					require.GreaterOrEqual(t, rows, int64(768), "over the cap, follow the target's path")
				} else {
					require.LessOrEqual(t, rows, int64(64), "the target's other memberships are not read")
				}
			}
			t.Logf("credential rows %d", rows)
		})
	}
}
