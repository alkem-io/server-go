# AGENTS.md — Collaboration (`cmd/collaboration`)

Read the root [AGENTS.md](../../AGENTS.md) first; its rules apply here. This page lists what differs.

- **Imported code.** This tree came from `alkem-io/collaboration-service` and was adapted in place
  ([IMPORTED.md](IMPORTED.md)). Keep changes small and in the style of the file you are in. It is not a
  template for new packages elsewhere in the repository.
- **Part of the root module.** There is no `go.mod` here: the import path is
  `github.com/alkem-io/server-go/cmd/collaboration/...`, and the binary is built from `cmd/server`. The root
  `make build`, `make lint` and `make test` cover this tree. CI covers it through the root module's jobs
  (`scripts/ci/check.sh`), which go further than the local targets: lint is always the whole module and the
  tests run under the coverage ratchet.
- **Round trip with File.** From the repository root, `make test-collaboration` builds the File binary and
  runs the integration test that saves and reloads a document through it; it needs `DATABASE_URL` and
  `NATS_URL` exported. `make test-collaboration-e2e` runs the `e2e`-tagged authorization and JavaScript-client
  tests: it installs the client's npm packages and fails on a skipped test. CI runs both
  (`scripts/ci/check.sh`).
- **Own configuration package.** `internal/config` here reads the environment for this service (root rule 9
  names the exception). Do not read environment variables anywhere else.
- **The supported deployment is one instance**: in-process hub, room metadata in the core PostgreSQL
  database, content saved through the File container, and document privileges asked of Core. The other
  adapters in the tree are not deployed. [README.md](README.md) describes the modes;
  [docs/files-and-documents.md](../../docs/files-and-documents.md#the-collaboration-service) describes the
  settings.
- **`openapi.yaml` is generated** by `apispec` from the Go sources and their handler annotations, tuned by
  `apispec.yaml`. Change the code or the annotations and regenerate it with the `openapi` target of the
  `Makefile` in this directory (it needs `apispec` on `PATH`); do not edit it by hand. The root drift check
  does not regenerate it.
- **The `Makefile` and `.githooks` here came with the import.** Where they and the root gates disagree, the
  root gates decide.
