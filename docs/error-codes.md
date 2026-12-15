# Client-actionable error codes

GraphQL refusals expose a stable `extensions.code`. Clients should use that code
for recovery decisions and display the accompanying message to the manager.

## Knowledge refresh

`refreshAgentKnowledge` uses these codes when a supported configuration change can
resolve a refusal. Queue admission confirms only that a refresh was queued; see
[virtual contributor configuration](virtual-contributor-configuration.md#refreshing-knowledge)
for completion and retry behavior.

| Code | Meaning | Recovery |
| --- | --- | --- |
| `KNOWLEDGE_REFRESH_SOURCE_REQUIRED` | Expert, generic or Libra Flow has no eligible selected source. | Select a space or owned knowledge base, then request refresh again. |
| `KNOWLEDGE_REFRESH_PUBLIC_SPACE_REQUIRED` | The manager can read the linked space, but the public post reader cannot. Refresh was refused before queueing. | Choose a public space or write knowledge for this contributor. |
| `KNOWLEDGE_REFRESH_UNSUPPORTED_ENGINE` | The contributor's engine does not support knowledge refresh. | Use a contributor engine that supports refresh. |
| `KNOWLEDGE_REFRESH_WEBSITES_ONLY` | Older Core versions refused Guidance refresh when knowledge was selected. This code is reserved and is no longer emitted. | On compatible Core, retry refresh. Guidance uses its three approved websites independently of selected knowledge; no source clearing is required. |

Management admission and source-read denials retain the existing API error codes.
