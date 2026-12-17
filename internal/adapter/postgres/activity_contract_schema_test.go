package postgres

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stretchr/testify/require"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	deploymentconfig "github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/testkit"
	"github.com/alkem-io/server-go/internal/testkit/consumers"
)

func TestActivityEventFactSchemas(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	registry, err := LoadRegistry(context.Background(), pgscope.New(pool), kind.GeneratedMirror(), consumers.Core(context.Background(), t, NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy())))
	require.NoError(t, err)
	const id = "00000000-0000-0000-0000-000000000008"
	for _, name := range []string{"post.published.v1", "post.response.created.v1", "member.joined.v1", "activity.whiteboard.created.v1", "activity.whiteboard.content.modified.v1", "activity.whiteboard.framing.content.modified.v1", "activity.memo.created.v1", "activity.callout.link.added.v1", "activity.calendar.event.created.v1", "activity.subspace.created.v1"} {
		t.Run(name, func(t *testing.T) {
			namespace, row, _ := strings.Cut(name, ".")
			payload := map[string]any{"authoring": false, "occurred_at": "2026-10-24T00:00:00Z", "scope_id": id, "root_space_id": id,
				"refs": map[string]any{"actors": []string{id}, "subjects": []string{id}}}
			conditional := []string{"scope_id", "root_space_id"}
			switch namespace {
			case "post":
				payload["post_id"], payload["parent_id"], payload["kind"], payload["notify"] = id, id, "text", false
				payload["parent_set_kind"], payload["parent_visibility"], payload["parent_type"] = "space", "published", "post"
				conditional = append(conditional, "parent_set_kind", "parent_visibility", "parent_type")
			case "member":
				payload["resource_id"], payload["resource_type"], payload["roles"], payload["origin"] = id, "space", []string{"member"}, "direct"
				payload["attribution"], payload["actor_facts"] = map[string]string{"effective": id, "member": id}, map[string]any{}
			case "activity":
				payload["subject_id"], payload["attribution"] = id, map[string]string{"effective": id}
				if row == "subspace.created.v1" {
					// subspace.created.v1 carries no parent_set_kind.
					payload["parent_type"] = "space"
					conditional = append(conditional, "parent_type")
				} else {
					payload["parent_set_kind"], payload["parent_visibility"] = "space", "published"
					conditional = append(conditional, "parent_set_kind", "parent_visibility")
				}
			}
			validate := func() error {
				raw, marshalErr := json.Marshal(payload)
				require.NoError(t, marshalErr)
				return registry.Schemas.Validate(namespace, row, raw)
			}
			require.NoError(t, validate())
			for _, field := range conditional {
				value := payload[field]
				delete(payload, field)
				require.Error(t, validate(), "missing required space fact %s", field)
				payload[field] = nil
				require.Error(t, validate(), "null required space fact %s", field)
				payload[field] = value
			}
			delete(payload, "authoring")
			require.Error(t, validate(), "old format cannot bypass the domain discriminator")
			payload["authoring"] = true
			require.Error(t, validate(), "authoring cannot carry fabricated space facts")
			for _, field := range conditional {
				delete(payload, field)
			}
			require.NoError(t, validate(), "authoring is a domain variant, not an old format")
			if namespace == "member" {
				payload["authoring"], payload["resource_type"] = false, "organization"
				require.NoError(t, validate(), "non-space joins remain valid durable facts")
				payload["root_space_id"] = id
				require.Error(t, validate(), "non-space join cannot fabricate a root")
				delete(payload, "root_space_id")
			}
			payload["undeclared"] = true
			require.Error(t, validate(), "facts remain closed")
		})
	}
}

// Two facts share one legacy activity type, which the public configuration lists once.
func TestActivityKindsListASharedLegacyKindOnce(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	_, err := pool.Exec(t.Context(), "ANALYZE public.attribute_type")
	require.NoError(t, err)
	config, err := NewStore(pgscope.New(pool), deploymentconfig.DefaultCorePolicy()).LoadPublicConfig(t.Context())
	require.NoError(t, err)
	types := make([]string, 0, len(config.ActivityKinds))
	for _, kind := range config.ActivityKinds {
		types = append(types, kind.Type)
	}
	require.Equal(t, 1, strings.Count(strings.Join(types, ","), "whiteboard-content-modified"), types)
}

func TestActivityProducerRoutesReadDeclaredIntent(t *testing.T) {
	t.Parallel()
	f := newSearchFixture(t)
	_, err := f.pool.Exec(f.ctx, "ANALYZE public.attribute_type")
	require.NoError(t, err)
	q := sqlc.New(f.pool)
	rows, err := q.ActivityProducerRoutes(f.ctx, sqlc.ActivityProducerRoutesParams{Intent: "createSpace", Subject: f.space})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "space.created.v1", rows[0].Kind)
	require.Equal(t, f.space, rows[0].AggregateID)
	rows, err = q.ActivityProducerRoutes(f.ctx, sqlc.ActivityProducerRoutesParams{Intent: "createPost", Subject: f.space})
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestActivityReferenceFoundations(t *testing.T) {
	t.Parallel()
	pool := testkit.RegistryDatabase(t)
	room, actor := nativeWriterRoom(t, pool)
	ctx := t.Context()
	var space, owner uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT parent.id,parent.created_by FROM entity child
 JOIN entity parent ON parent.id=child.parent_id WHERE child.id=$1`, room).Scan(&space, &owner))
	q := sqlc.New(pool)
	absent := uuid.New()
	now := time.Now().UTC()
	for i, tc := range []struct {
		name      string
		initiator *uuid.UUID
		listed    bool
		outcome   string
	}{
		{"absent", nil, false, "applied"}, {"present", &owner, true, "applied"},
		{"unlisted", &owner, false, "invalid"}, {"nonexistent", &absent, true, "invalid"},
		{"non_actor", &room, true, "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attribution := map[string]uuid.UUID{"effective": actor, "member": actor}
			refs := []uuid.UUID{actor}
			if tc.initiator != nil {
				attribution["initiator"] = *tc.initiator
				if tc.listed {
					refs = append(refs, *tc.initiator)
				}
			}
			payload, err := json.Marshal(map[string]any{"resource_id": space, "resource_type": "space", "roles": []string{"member"},
				"origin": "direct", "attribution": attribution, "occurred_at": now.Format(time.RFC3339Nano), "authoring": false,
				"scope_id": space, "root_space_id": space, "refs": map[string][]uuid.UUID{"actors": refs, "subjects": {actor}}, "actor_facts": map[string]any{}})
			require.NoError(t, err)
			var initiator *uuid.UUID
			require.NoError(t, pool.QueryRow(ctx, `SELECT initiator_id FROM activity_projection('member.joined.v1',$1::jsonb,$2)`, payload, i+1).Scan(&initiator))
			require.Equal(t, tc.initiator, initiator, "the optional projection fact remains unchanged")
			row, err := q.MaterializeActivity(ctx, sqlc.MaterializeActivityParams{Kind: "member.joined.v1", Payload: payload, OutboxID: int64(i + 1), SourceCreatedAt: now})
			require.NoError(t, err)
			require.Equal(t, tc.outcome, row.Outcome)
			if row.Outcome == "applied" {
				require.Equal(t, []uuid.UUID{space}, row.Spaces, "the live signal keys every space whose feed holds the row")
				var same bool
				require.NoError(t, pool.QueryRow(ctx, `SELECT a.payload=$1::jsonb FROM activity a
 JOIN activity_projection('member.joined.v1',$1::jsonb,$2) p ON p.id=a.id AND p.created_at=a.created_at`, payload, i+1).Scan(&same))
				require.True(t, same, "retiring the duplicate column loses no immutable payload fact")
			}
		})
	}
	var rows int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM activity`).Scan(&rows))
	require.Equal(t, 2, rows, "invalid projection or reference writes leave no activity")
	var retired, referencesMatch bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM pg_attribute
 WHERE attrelid='activity'::regclass AND attname='initiator_id' AND NOT attisdropped)`).Scan(&retired))
	require.True(t, retired)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*)=4 AND bool_and(a.attnotnull AND c.confdeltype=CASE WHEN a.attname='actor_id' THEN 'a'::"char" ELSE 'c'::"char" END) FROM pg_constraint c
 JOIN pg_attribute a ON a.attrelid=c.conrelid AND a.attnum=c.conkey[1]
 WHERE c.conrelid='activity'::regclass AND c.contype='f' AND c.confrelid='entity'::regclass
 AND cardinality(c.conkey)=1 AND a.attname=ANY(ARRAY['actor_id','subject_id','scope_id','root_id'])`).Scan(&referencesMatch))
	require.True(t, referencesMatch, "deletion removes owned activity and preserves the actor reference")
}
