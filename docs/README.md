# Documentation

These pages describe the Alkemio server as it is built. Each statement was checked against the code, the schema in
`db/schema.sql` and the seed tables in `db/seed/`.

| Page | Covers |
|---|---|
| [Architecture](architecture.md) | The binaries and images, the layers under `internal/`, data stores, request flow and code generation |
| [Data model](data-model.md) | The entity tree, entity types and kinds, references, profiles, and how the schema is maintained |
| [Authorization](authorization.md) | Privileges, credentials and roles, the rule tables, the evaluator and how a verdict is reached |
| [Actors and membership](actors-and-membership.md) | Users, organizations, agents and spaces as actors; accounts, licensing, roles and membership |
| [Spaces and content](spaces-and-content.md) | Spaces, stages, posts, forms, forums, packs and hubs, templates, space creation and deletion |
| [Files and documents](files-and-documents.md) | The file container, uploads, file reads, images, office editing, signing and co-editing |
| [Messaging and Matrix](messaging-and-matrix.md) | Rooms, participants, messages, sync and the Matrix client API |
| [Events, notifications and search](events-notifications-search.md) | The outbox, the event stream and its consumers, notifications, activity and search |
| [Identity and sessions](identity-and-sessions.md) | Kratos and Hydra, sessions and tokens, gateway admission, API keys and configuration |
| [Development](development.md) | Toolchain, local stack, Makefile targets, generators, database lifecycle, quality gates and CI |

Decisions are recorded in two places, described in the [constitution](../CONSTITUTION.md#5-decisions):

| Registry | Holds |
|---|---|
| [Architecture decision records](adr/README.md) | Choices about how the server is built |
| [Decision registry](decisions/README.md) | Every other choice worth remembering: product, policy, scope, process |
