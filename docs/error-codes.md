# Client-actionable error codes

GraphQL refusals expose a stable `extensions.code`. Clients should use that code
for recovery decisions and display the accompanying message to the manager.

## Knowledge refresh

`refreshAgentKnowledge` uses these codes for the refusals a manager can act on.
What resolves each differs. A missing source is resolved on the same contributor,
by selecting one. An unsupported engine is not: a contributor's engine cannot be
changed, so the manager must use or create a contributor on an engine that
supports refresh. Queue admission confirms only that a refresh was queued; see
[virtual contributor configuration](virtual-contributor-configuration.md#refreshing-knowledge)
for completion and retry behavior.

| Code | Meaning | Recovery |
| --- | --- | --- |
| `KNOWLEDGE_REFRESH_SOURCE_REQUIRED` | Expert, generic or Libra Flow has no eligible selected source. | Select a space or owned knowledge base, then request refresh again. |
| `KNOWLEDGE_REFRESH_PUBLIC_SPACE_REQUIRED` | The manager can read the linked space, but the public post reader cannot. Refresh was refused before queueing. | Choose a public space or write knowledge for this contributor. |
| `KNOWLEDGE_REFRESH_UNSUPPORTED_ENGINE` | The contributor's engine does not support knowledge refresh. | Retrying or editing this contributor does not help. Use or create a contributor on an engine that supports refresh. |

Management admission and source-read denials retain the existing API error codes.
