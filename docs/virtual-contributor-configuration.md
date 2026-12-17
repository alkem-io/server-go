# Virtual contributor configuration

Managers can keep using `createAgent` and `updateAgent`. Configuration patches merge
with saved configuration. Omitting the API key preserves its sealed secret. Never
put a key in a script, a query document, a commit, or an outbox message. Supply it
only through the private API over the deployment's authenticated connection.

Use provider model identifiers, for example `gpt-6-luna`, in `config.model` for
`generic` and `openai-assistant`. Omitting the model on creation, or setting it to
`null` on update, leaves model selection to the provider worker. A generic persona
with no external key continues to use the platform model.

Before migrating an existing OpenAI assistant, inspect its current configuration
as its manager and record the intended instructions and provider model. A saved
`external.assistant_id` identifies a retired persona. Do not silently substitute
new instructions for it. After the compatible worker supports the Responses API,
a manager can explicitly clear the identifier and save the desired instructions with this mutation.

```graphql
mutation ConfigureContributor($id: UUID!, $config: JSON!) {
  updateAgent(id: $id, config: $config) { id config }
}
```

Pass these variables through the authenticated client, substituting the contributor
UUID and the instructions the owner approved.

```json
{
  "id": "<contributor UUID>",
  "config": {
    "model": "gpt-6-luna",
    "prompts": ["<owner-approved instructions>"],
    "external": {"assistant_id": null}
  }
}
```

The sealed key remains associated with the persona. Read back `config` and confirm
the model, prompts, and cleared identifier before asking a test question. Core
continues to pass an uncleared identifier to the worker. Refusing that retired
configuration, and executing Responses requests, require the compatible worker.
No account is migrated automatically.

The workshop is a saved graph on a generic contributor. Create the contributor
on the `generic` engine and save the JSON object in
[prompt-graphs/workshop-design.json](prompt-graphs/workshop-design.json) as
`config.prompt_graph` using the same mutation. Select its intended knowledge
source using the existing knowledge configuration before asking it a question.
There is no separate workshop engine: `libra-flow` stays in the catalogue,
disabled and without a route, and no contributor can be created on it. The
migration named `vc_retire_libra_flow` moved its contributors to `generic`, giving
the workshop graph to any that had no saved graph and leaving a saved one as it was.
The graph retrieves `{bok_id}-knowledge`. It cannot select an unrelated collection.
Typed graphs may contain at most 50 nodes and 100 edges. Each `retrieve` node
accepts an optional integer `n_results` from 1 through 50 (worker default 10) and
an optional integer `max_context_chars` from 1000 through 120000 (worker default
20000). Omit a setting to use its default; null, booleans, strings and fractional
values are refused. Creation and editing use these same limits. A rejected create
is rolled back, and a rejected edit leaves the saved graph unchanged.

The schema also accepts the prior graph format. Partial updates to that legacy
graph preserve omitted fields. Saving a complete graph replaces the previous graph
when switching formats in either direction. A partial patch that would mix the two
formats is refused. Apply migrations before restarting Core. The declaration update
is the migration named `vc_prompt_graph_schema`.

The worker must support typed nodes, conditional edges and the public workshop
graph before enabling this configuration in the client. Verify the workshop over
several turns, including generation and refinement, against the saved knowledge.
Reingestion and live provider checks are operator actions. Deploy compatible Core
and workers before exposing refresh in the client. The worker must implement the
version 1 ingestion commands and completion contract before a refresh can finish.

## Refreshing knowledge

Apply all pending migrations before starting Core: it starts only on a database at
its newest migration, which is the one named `vc_retire_libra_flow`. Knowledge
refresh comes with the migration named `vc_ingestion_commands` (the numbers follow
`develop`, the names are stable). A manager queues a refresh through
the authenticated private API.

```graphql
mutation RefreshKnowledge($id: UUID!) {
  refreshAgentKnowledge(id: $id) { id }
}
```

This uses the existing contributor update admission. Refreshes of selected knowledge
also use the existing selected-source read, just like setting knowledge. Linked-space
refresh additionally requires the anonymous post reader to read the selected space
before queue admission, even for an older saved selection. If public read is refused,
Core returns `KNOWLEDGE_REFRESH_PUBLIC_SPACE_REQUIRED` with the message "Choose a
public space or write knowledge for this contributor." No job or event is created,
no previous job is superseded, and the ingestion timestamp and saved selection stay
unchanged. Dependency failures remain retriable. Owned knowledge and website-backed
guidance retain their existing admission, including Guidance with a saved private
selection. Client filtering of wizard choices and translation of this code are
maintained separately. A successful response confirms queue admission. It does not
confirm indexing. The worker fetches its input from Core's internal h2c
listener at `/internal/ai/ingestions/{invocation}?agent_id={agent}`. Source text,
prompts and keys never appear on the bus. A stale selection returns 404. A temporary read
failure returns 503 and must be retried, never treated as an empty index. A permanent
capture limit closes the ingestion as failed before returning 404. If that close
fails, Core returns 503 so the delivery remains retriable. Core emits one warning
event with reason `vc_capture_limit`, the contributor and source ids and the limit
kind for each refused ingestion read and linked question revision check; it never
logs source text, titles, message text or keys.

Owned knowledge includes only published post descriptions under that contributor's
exact knowledge base, read as the admitting caller. Linked spaces include public
space descriptions and published post descriptions, including readable subspaces,
through the anonymous reader. Drafts and unreadable content are excluded.
Core rechecks the linked space's public content access for every question and retry.
If the space becomes restricted, Core closes the invocation as failed and returns
404 to the worker. A previously indexed collection alone cannot authorize retrieval.

A terminal failure on a question leaves it marked failed. Core attempts one
fixed retry notice in the same conversation or comment chain, with the same
reply permission, correlation, deduplication and reset checks. It discards
any body and continuation supplied with a failure. The notice stays out of
later model history. Ingestion jobs never post a reply.

Both linked ingestion and every linked question input include `knowledgeRevision`,
a lowercase SHA-256 digest of the same complete public snapshot, sorted by stable
identity and serialized as JSON. Query input carries only the digest, without source
documents. The paired worker must compare it with the active published index revision
before model, embedding, retrieval or graph calls and refuse any mismatch. Changes to
public descendants, published posts or their text invalidate that revision even while
the root remains public. Refresh before using the changed snapshot. Owned, guidance
and unlinked inputs omit the revision. This private contract requires the matched worker
update and reingestion before rollout; the worker consumer is maintained separately.

Core captures one complete repeatable-read snapshot. It rejects a truncated page,
more than 4 MiB of UTF-8 title and description text or more than 1,000 visited
nodes. The node budget includes the root, metadata-only spaces, and each
candidate post, including drafts and hidden posts. The fixed source locators
are bounded by the node count. Only readable, published posts can enter the documents.
Spaces are bounded only by the shared 1,000-candidate budget; each parent admits at
most 100 readable posts. A complete empty `documents` array is valid and lets the
worker remove previously indexed material.

These limits bound what is captured and what a probe returns, not the rows read on
the way. The probe that looks for a parent's spaces or posts returns at most one key
past the budget. How many rows the database reads to find those keys depends on the
plan it chooses and is not bounded by the budget: when it walks the parent's children
in index order it stops one key past the budget, and with other plans it can read all
of a parent's children or more.

Expert and generic contributors use the selected space or owned base.
Guidance queues one website command containing the ordered `baseUrls` snapshot
`["https://alkem.io","https://welcome.alkem.io","https://www.alkemio.org"]`,
independently of any selected knowledge source. Its input contains `personaId`,
`purpose:"knowledge"`, `type:"website"` and `baseUrls`, without a knowledge ID,
revision or documents. The paired worker publishes the three sites as one indivisible
version and sends one terminal result. Callers cannot select a website. OpenAI
assistant configurations do not support this refresh command. Refusals use GraphQL
`extensions.code` so clients can choose the recovery action in the
[error code catalogue](error-codes.md#knowledge-refresh).

The persona and, for knowledge captures, the source are checked again when fetching.
A newer refresh supersedes unfinished jobs from the previous refresh.

The outbox publishes version 1 envelopes on
`alkemio.ai.ingest.space.<agent UUID>` or
`alkemio.ai.ingest.website.<agent UUID>`, carrying `invocation_id` and `agent_id`.
Workers confirm publication of `{v:1,invocation_id,agent_id,failed:boolean}` to
`alkemio.ai.ingest.completion` before acknowledging commands. Core admits each
completion transactionally and confirms its JetStream acknowledgment. A successful
job updates `ai_persona.knowledge_ingested_at`. Failed, stale and duplicate completions cannot
advance that timestamp. A late success from a superseded refresh or a job whose
selected knowledge capture source has changed is ignored or recorded as failed.
Changing Guidance's selected knowledge does not invalidate its website command.
Ingestion produces no chat reply.

Managers can read status through the private query:

```graphql
query KnowledgeRefreshStatus($id: UUID!) {
  agentKnowledgeRefresh(id: $id) { lastCompletedAt inProgress }
}
```

It requires both `READ` and `UPDATE` on the contributor, just like refresh admission.
`lastCompletedAt` is null before the current persona's first successful refresh.
`inProgress` means an ingest operation is pending or running for that contributor.
A retained success timestamp does not guarantee that the current source is eligible.
Deploy this Core query before updating the settings card to use it; no migration is needed.

Operators can inspect individual operations using their existing database access.
Bind `$1` to the contributor UUID in these read-only queries. The refresh mutation
itself reports admission only.

```sql
SELECT id, status, finished_at, error
FROM ai_invocation
WHERE agent_id = $1 AND operation = 'ingest'
ORDER BY created_at DESC, id DESC;

SELECT p.knowledge_ingested_at
FROM agent a JOIN ai_persona p ON p.id = a.ai_persona_id
WHERE a.id = $1;
```

A previous success timestamp remains visible while a newer refresh is pending or
has failed. Each refresh has one correlated job, including guidance. Do not retry a stale invocation directly;
request another refresh through the private mutation after correcting its source.

After compatible Core and workers are running, refresh one disposable contributor,
wait for a successful timestamp and verify a known answer. Edit and refresh the
source, then remove content and refresh again, verifying the changed answer and
removal. Repeat with guidance's three public collections and a workshop's selected
knowledge. These end-to-end worker/index checks remain operator actions.

## Conversation history

Direct and group questions include at most 20 prior turns in chronological order,
with human and assistant roles, edits applied and redacted, owner-only, state,
future and pre-reset rows excluded. An attachment is a turn only for its caption:
its body is sent when a separate file name is stored beside it and the two differ,
and a file name is never sent.

Core looks for those turns only among the 2,000 newest stored rows of the room
before the question, read through the room's scope/timestamp index, and runs the
redaction and edit checks on those rows alone. Every stored row of the room
counts towards the 2,000, not only messages: each edit, redaction, reaction,
membership or call event and each read marker is a row. A read marker is added
each time a reader's position advances, up to three kinds per reader, so a group
where many people read along fills the window faster than its messages do.

An earlier turn that lies outside those 2,000 rows is never sent to the engine,
even when fewer than 20 turns were found inside them. When fewer than 20 of the
2,000 rows can be admitted, the engine receives only those; when none can, it
receives no history.
A comment chain is read the same way over its own replies: the 2,000 newest rows
of the chain before the question.

## Verification on disposable services

The offline checks compile the service tests but do not execute them. The operator
must provide a fresh migrated PostgreSQL with the native authorization extension,
NATS JetStream, Redis and Elasticsearch using isolated disposable resources. Do
not point these commands at an existing account or shared services.

Export the connection variables before running these checks.

```sh
go test -race -count=1 -v ./cmd/core \
  -run '^(TestMatrixVCInvocationOverHTTP|TestVCReplyDropsResetBetweenAdmissionAndInsert|TestVCInvocationSQLSends|TestVCInvocationHistory.*|TestCreateAndUpdateAgentOverHTTP|TestContributorModelMigrationAndWorkshopPersistence|TestVCKnowledgeRefresh.*|TestVCLinkedSpaceAdmissionReadsOnlyParent)$'
go test -race -count=1 -v ./internal/adapter/postgres \
  -run '^(TestVCTransitionRollsBackWhenKnownInvocationDisappears|TestVCInvocationConfigurationAndHistory|TestVCInvocationConversationCandidateWork)$'
make schema-check
make check-gates drift-checks lint
```

`make schema-check` must also use a disposable database (its `LEDGER_DB` option
recreates the public schema). Inspect the verbose test output for skips. The
history tests cover direct and group conversations, comment chains, the twenty
turn bound, the fixed window of the newest rows with redactions and read markers
in it, ordering and roles, another room, private messages, redactions, future
turns, retries and resets. The configuration test verifies an explicit identifier
clear preserves the ciphertext, preserves partial legacy graph updates, saves the
actual workshop graph to a generic contributor, and creates a keyless generic
contributor.

The ingestion tests cover private GraphQL denial, exact owned-base isolation,
public-space reads, mixed-visibility descendants, admission without feed rows,
source and kind mismatches, failed and truncated reads,
repeated fetches/completions, atomic website success/failure, superseded refreshes, late
success after a source change, update and deletion, h2c and JetStream
commands/completions without chat output. They are compiled offline;
the operator must run them against the disposable services before rollout.
