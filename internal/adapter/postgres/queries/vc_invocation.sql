-- name: VCInvocationCandidates :many
-- One binding per conversation or per content reply chain.
-- Sorted key sets give each small catalogue one bounded primary-key read.
WITH source AS MATERIALIZED (
 SELECT m.sender_id, m.payload->>'body' AS body, COALESCE(m.reply_root_id,m.id) AS chain, r.kind
 FROM message m JOIN room r ON r.id=m.scope_id JOIN entity sender ON sender.id=m.sender_id
 WHERE m.id=sqlc.arg(message)::uuid AND r.id=sqlc.arg(room)::uuid
   AND m.owner_actor_id IS NULL AND NOT message_redacted(m.id)
   AND sender.entity_type<>'virtual_contributor'
), candidates AS (
 SELECT unnest(sqlc.arg(mentions)::uuid[]) AS actor FROM source
 UNION
 SELECT b.agent_id FROM source s CROSS JOIN LATERAL (
  SELECT room_id,reply_root_id,agent_id FROM room_agent_reply
  WHERE (room_id,reply_root_id)>=(sqlc.arg(room)::uuid,s.chain) ORDER BY room_id,reply_root_id LIMIT 1
 ) b WHERE s.kind NOT IN ('direct','group') AND b.room_id=sqlc.arg(room)::uuid AND b.reply_root_id=s.chain
 UNION
 SELECT c.actor_id FROM source s JOIN credential c ON c.resource_id=sqlc.arg(room)::uuid
   AND c.role::public.authz_relation IN ('member'::public.authz_relation,'admin'::public.authz_relation)
 WHERE s.kind IN ('direct','group') AND c.actor_type='virtual_contributor'
), candidate_keys AS MATERIALIZED (
 SELECT ARRAY(SELECT actor FROM candidates ORDER BY actor) AS ids
), eligible AS MATERIALIZED (
 SELECT a.id,a.ai_persona_id FROM candidate_keys k CROSS JOIN LATERAL (
  SELECT id,ai_persona_id FROM agent
  WHERE id>=k.ids[1] AND id<=k.ids[cardinality(k.ids)] AND id=ANY(k.ids)
    AND entity_type='virtual_contributor'
  ORDER BY id LIMIT cardinality(k.ids)
 ) a
 WHERE public.actor_active(a.id)
), allowed AS MATERIALIZED (
 SELECT e.id,e.ai_persona_id FROM public.authz_holders(ARRAY[sqlc.arg(room)::uuid],ARRAY['CREATE_MESSAGE_REPLY']::public.authz_privilege[],
  ARRAY['held','identity','audience']::public.authz_subject_match[], ARRAY(SELECT id FROM eligible)) AS h(target,actor,privilege)
 JOIN eligible e ON e.id=h.actor
), accounts AS MATERIALIZED (
 SELECT id,parent_id FROM entity WHERE id=ANY(ARRAY(SELECT id FROM allowed))
), persona_keys AS MATERIALIZED (
 SELECT ARRAY(SELECT DISTINCT ai_persona_id FROM allowed WHERE ai_persona_id IS NOT NULL ORDER BY ai_persona_id) AS ids
), personas AS MATERIALIZED (
 SELECT p.id,p.engine FROM persona_keys k CROSS JOIN LATERAL (
  SELECT id,engine FROM ai_persona
  WHERE id>=k.ids[1] AND id<=k.ids[cardinality(k.ids)] AND id=ANY(k.ids)
    AND engine=ANY(sqlc.arg(engines)::text[])
  ORDER BY id LIMIT cardinality(k.ids)
 ) p
)
SELECT f.agent,f.account,f.engine,f.sender,f.body,f.chain,f.conversation
FROM source s CROSS JOIN LATERAL (
 SELECT e.id AS agent, a.parent_id AS account, p.engine,
  COALESCE(s.sender_id,'00000000-0000-0000-0000-000000000000')::uuid AS sender,
  COALESCE(s.body,'')::text AS body, s.chain::uuid AS chain, s.kind IN ('direct','group') AS conversation
 FROM allowed e JOIN accounts a ON a.id=e.id JOIN personas p ON p.id=e.ai_persona_id OFFSET 0
) f ORDER BY f.agent;

-- name: CreateVCInvocations :many
-- Only newly admitted invocations install a binding. A room or chain keeps its first binding in agent order.
WITH created AS (
 INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id,created_at)
 SELECT b.id,(sqlc.arg(agents)::uuid[])[b.position::int],sqlc.arg(sender)::uuid,'query',sqlc.arg(room)::uuid,
  (sqlc.arg(accounts)::uuid[])[b.position::int],sqlc.arg(requested_at)::timestamptz
 FROM unnest(sqlc.arg(ids)::uuid[]) WITH ORDINALITY AS b(id,position)
 ORDER BY b.position
 ON CONFLICT(id) DO NOTHING RETURNING id,target_id,agent_id
), conversation AS (
 INSERT INTO room_agent(room_id,agent_id)
 SELECT target_id,agent_id FROM created WHERE sqlc.narg(chain)::uuid IS NULL ORDER BY agent_id LIMIT 1
 ON CONFLICT(room_id) DO NOTHING
), reply AS (
 INSERT INTO room_agent_reply(room_id,reply_root_id,agent_id)
 SELECT target_id,sqlc.narg(chain)::uuid,agent_id FROM created WHERE sqlc.narg(chain)::uuid IS NOT NULL ORDER BY agent_id LIMIT 1
 ON CONFLICT(room_id,reply_root_id) DO NOTHING
)
SELECT id FROM created ORDER BY agent_id;

-- name: StartVCInvocationInput :one
-- Preparing the engine input starts a pending invocation. Its retry reads the same input while running.
WITH input AS MATERIALIZED (
SELECT i.invocation_tuple, i.agent_id, i.on_behalf_of, i.status,
 i.created_at > COALESCE(b.reset_at,'-infinity') AS after_reset,
 COALESCE(m.payload->>'body','')::text AS body,
 p.id AS persona, p.config, p.engine, a.knowledge_entity_id,
 COALESCE(CASE WHEN b.agent_id=i.agent_id THEN b.external_ref END,c.external_ref,'')::text AS external_ref,
 COALESCE(k.id,'00000000-0000-0000-0000-000000000000')::uuid AS secret_id, k.ciphertext
FROM (SELECT ctid::tid AS invocation_tuple,id,agent_id,on_behalf_of,created_at,target_id,operation,status
 FROM ai_invocation WHERE id>=sqlc.arg(id)::uuid ORDER BY id LIMIT 1) i
 CROSS JOIN LATERAL (
  SELECT id,entity_type,ai_persona_id,knowledge_entity_id FROM agent WHERE id>=i.agent_id ORDER BY id LIMIT 1
 ) a
 CROSS JOIN LATERAL (
  SELECT id,config,engine,NULLIF(config#>>'{external,secret_id}','')::uuid AS secret_ref
  FROM ai_persona WHERE id>=a.ai_persona_id ORDER BY id LIMIT 1
 ) p
 JOIN room r ON r.id=i.target_id JOIN message m ON m.id=sqlc.arg(message)::uuid AND m.scope_id=r.id AND m.sender_id=i.on_behalf_of
 LEFT JOIN room_agent b ON b.room_id=r.id
 LEFT JOIN room_agent_reply c ON c.room_id=r.id AND c.reply_root_id=COALESCE(m.reply_root_id,m.id) AND c.agent_id=i.agent_id
 LEFT JOIN LATERAL (
  SELECT id,owner_entity_id,kind,ciphertext FROM secret WHERE id>=p.secret_ref ORDER BY id LIMIT 1
 ) k ON k.id=p.secret_ref AND k.owner_entity_id=p.id AND k.kind='api_key'
WHERE i.id=sqlc.arg(id)::uuid AND a.id=i.agent_id AND p.id=a.ai_persona_id AND a.entity_type='virtual_contributor'
 AND i.operation='query' AND i.status IN ('pending','running')
 AND m.owner_actor_id IS NULL AND NOT message_redacted(m.id)
 AND EXISTS (SELECT FROM public.authz_holders(ARRAY[r.id],ARRAY['CREATE_MESSAGE_REPLY']::public.authz_privilege[],
  ARRAY['held','identity','audience']::public.authz_subject_match[],ARRAY[i.agent_id]))
), started AS (
 UPDATE ai_invocation i SET status='running'
 WHERE i.id=sqlc.arg(id)::uuid AND i.status='pending'
 AND i.ctid=(SELECT invocation_tuple FROM input WHERE input.status='pending' AND input.after_reset)
 RETURNING i.id
)
SELECT agent_id,on_behalf_of,body,persona,config,engine,knowledge_entity_id,external_ref,secret_id,ciphertext
FROM input WHERE after_reset AND (status='running' OR EXISTS (SELECT FROM started));

-- name: ReadVCInvocationHistory :many
-- The engine's history: the latest messages up to the asking message, oldest first. Outside conversations they are the
-- asking message's reply thread, as legacy sent (ai.server.service.ts:227-260); in a direct or group conversation they
-- are the room's, and a direct chat's start after its reset. Only the invoking agent's own messages are the assistant's
-- (legacy's sender check at ai.server.service.ts:253 never matched an actor id). With entity contents, the commented
-- post's description comes first, as a human turn. Notices, such as the one a reset posts, are no part of it.
WITH scope AS MATERIALIZED (
 SELECT m.scope_id AS room,r.kind IN ('direct','group') AS conversation,COALESCE(m.reply_root_id,m.id) AS root,
  m.origin_server_ts AS until,COALESCE(floor(extract(epoch FROM b.reset_at)*1000)::bigint,0) AS since,p.description
 FROM message m JOIN room r ON r.id=m.scope_id JOIN entity re ON re.id=r.id
 LEFT JOIN room_agent b ON b.room_id=r.id AND r.kind='direct'
 LEFT JOIN entity pe ON pe.id=re.parent_id AND pe.entity_type='post' AND sqlc.arg(entity_contents)::boolean
 LEFT JOIN profile p ON p.entity_id=pe.id
 WHERE m.id=sqlc.arg(message)::uuid
), kinds AS MATERIALIZED (
 SELECT id FROM attribute_type WHERE namespace='native' AND kind='message' AND name IN ('text','media')
), candidates AS MATERIALIZED (
 SELECT h.* FROM scope s CROSS JOIN LATERAL (
  SELECT m.id,m.sender_id,m.origin_server_ts,m.payload FROM message m
  WHERE s.conversation AND m.scope_id=s.room AND m.origin_server_ts>s.since AND m.origin_server_ts<=s.until
   AND m.kind_id=ANY(ARRAY(SELECT id FROM kinds)) AND m.owner_actor_id IS NULL AND NOT message_redacted(m.id)
   AND m.payload->>'text_type' IS DISTINCT FROM 'notice'
  ORDER BY m.origin_server_ts DESC LIMIT sqlc.arg(message_limit)::int
 ) h
 UNION ALL
 SELECT h.* FROM scope s CROSS JOIN LATERAL (
  SELECT m.id,m.sender_id,m.origin_server_ts,m.payload FROM message m
  WHERE NOT s.conversation AND m.reply_root_id=s.root AND m.origin_server_ts<=s.until
   AND m.kind_id=ANY(ARRAY(SELECT id FROM kinds)) AND m.owner_actor_id IS NULL AND NOT message_redacted(m.id)
   AND m.payload->>'text_type' IS DISTINCT FROM 'notice'
  ORDER BY m.origin_server_ts DESC LIMIT sqlc.arg(message_limit)::int
 ) h
 UNION ALL
 SELECT m.id,m.sender_id,m.origin_server_ts,m.payload FROM scope s JOIN message m ON m.id=s.root
 WHERE NOT s.conversation AND m.kind_id=ANY(ARRAY(SELECT id FROM kinds)) AND m.owner_actor_id IS NULL
  AND NOT message_redacted(m.id) AND m.payload->>'text_type' IS DISTINCT FROM 'notice'
), latest AS MATERIALIZED (
 SELECT * FROM candidates ORDER BY origin_server_ts DESC LIMIT sqlc.arg(message_limit)::int
)
SELECT history.role,history.content FROM (
 SELECT 0::bigint AS ts,'human'::text AS role,COALESCE(s.description,'')::text AS content FROM scope s WHERE btrim(COALESCE(s.description,''))<>''
 UNION ALL
 SELECT m.origin_server_ts,CASE WHEN m.sender_id IS DISTINCT FROM sqlc.arg(agent)::uuid THEN 'human' ELSE 'assistant' END,COALESCE(COALESCE(e.payload,m.payload)->>'body','')
 FROM latest m LEFT JOIN LATERAL (
  SELECT e.payload FROM message e
  WHERE e.relation_id=m.id AND e.relation_kind='replace' AND e.owner_actor_id IS NULL AND NOT message_redacted(e.id)
   AND e.kind_id=(SELECT id FROM attribute_type WHERE namespace='native' AND kind='message' AND name='replace')
  ORDER BY e.origin_server_ts DESC LIMIT 1
 ) e ON true
) history
WHERE btrim(history.content)<>''
ORDER BY history.ts;

-- name: ReadVCReplyTarget :one
SELECT i.agent_id,i.target_id,i.created_at,p.engine,r.kind IN ('direct','group') AS conversation,
 COALESCE(m.reply_root_id,m.id)::uuid AS chain
FROM (SELECT * FROM ai_invocation WHERE id>=sqlc.arg(id)::uuid ORDER BY id LIMIT 1) i
 CROSS JOIN LATERAL (
  SELECT id,entity_type,ai_persona_id FROM agent WHERE id>=i.agent_id ORDER BY id LIMIT 1
 ) a
 CROSS JOIN LATERAL (
  SELECT id,engine FROM ai_persona WHERE id>=a.ai_persona_id ORDER BY id LIMIT 1
 ) p
 JOIN room r ON r.id=i.target_id JOIN message m ON m.id=sqlc.arg(message)::uuid AND m.scope_id=r.id AND m.sender_id=i.on_behalf_of
 LEFT JOIN room_agent b ON b.room_id=r.id
WHERE i.id=sqlc.arg(id)::uuid AND a.id=i.agent_id AND p.id=a.ai_persona_id AND a.entity_type='virtual_contributor'
 AND i.operation='query' AND i.status='done' AND i.created_at>COALESCE(b.reset_at,'-infinity')
 AND m.owner_actor_id IS NULL AND NOT message_redacted(m.id)
 AND EXISTS (SELECT FROM public.authz_holders(ARRAY[r.id],ARRAY['CREATE_MESSAGE_REPLY']::public.authz_privilege[],
  ARRAY['held','identity','audience']::public.authz_subject_match[],ARRAY[i.agent_id]));

-- name: ReadVCCompletionTarget :one
SELECT agent_id,target_id,on_behalf_of,account_id,created_at,status,operation FROM ai_invocation WHERE id=$1;

-- name: EnabledVCSubjects :many
SELECT name,COALESCE(subject,'')::text AS subject,capabilities FROM ai_engine WHERE enabled AND subject IS NOT NULL ORDER BY name;

-- name: TransitionVCInvocation :one
-- Use the primary-key arbiter even on a sparse table. The caller rolls back an insert if the known row disappeared.
INSERT INTO ai_invocation(id,agent_id,on_behalf_of,operation,target_id,account_id,created_at)
VALUES(sqlc.arg(id),sqlc.arg(agent),sqlc.arg(sender),'query',sqlc.arg(room),sqlc.arg(account),sqlc.arg(requested_at))
ON CONFLICT(id) DO UPDATE SET status=sqlc.arg(next_status)::text,finished_at=now()
WHERE ai_invocation.id=sqlc.arg(id)::uuid AND ai_invocation.status=sqlc.arg(current_status)::text
RETURNING (old.id IS NOT NULL)::boolean AS transitioned;

-- name: ContinueVCBinding :exec
-- Bindings are write-once. Resolve the reply-chain key once and use its tuple address in this statement.
WITH conversation AS (
 UPDATE room_agent SET external_ref=sqlc.arg(external_ref)::text
 WHERE sqlc.narg(chain)::uuid IS NULL AND room_id=sqlc.arg(room)::uuid AND agent_id=sqlc.arg(agent)::uuid
  AND external_ref IS NULL AND sqlc.arg(requested_at)::timestamptz>COALESCE(reset_at,'-infinity')
)
UPDATE room_agent_reply b SET external_ref=sqlc.arg(external_ref)::text
WHERE sqlc.narg(chain)::uuid IS NOT NULL AND b.room_id=sqlc.arg(room)::uuid AND b.agent_id=sqlc.arg(agent)::uuid
 AND b.reply_root_id=sqlc.narg(chain)::uuid AND b.external_ref IS NULL AND b.ctid=(
  SELECT p.ctid FROM (
   SELECT room_id,reply_root_id,ctid FROM room_agent_reply
   WHERE (room_id,reply_root_id)>=(sqlc.arg(room)::uuid,sqlc.narg(chain)::uuid) ORDER BY room_id,reply_root_id LIMIT 1
  ) p WHERE p.room_id=sqlc.arg(room)::uuid AND p.reply_root_id=sqlc.narg(chain)::uuid
 );
