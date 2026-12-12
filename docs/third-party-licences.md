# Third-party licences

What the binaries and images of this repository are built from, the licence each part is under, where it is
fetched from, and what that obliges us to do when an image is published. It is a reading of licence files as
of December 2026 (`go.mod` at Go 1.27.4, Alpine 3.24), not legal advice.

The repository itself is under the EUPL v. 1.2 ([LICENSE](../LICENSE)).

## How this was established

- **Go modules:** `go list -deps` over each `cmd/` binary (with the `vips` and `musl` tags for the file and
  importer binaries) gives the modules that are compiled. Each module's licence files were read from the
  module cache and classified by their text; the ambiguous ones were read by hand.
- **Native packages:** `apk add --simulate` and `apk info --license` in `alpine:3.24` for the packages the
  file image installs.
- **Not established:** see [Not covered](#not-covered).

## Go modules

110 third-party modules are compiled. 104 reach a shipped binary; 6 are test or tooling only (`testify`,
`miniredis`, `pgxmock`, `gopher-lua`, `golang.org/x/tools`, `golang.org/x/mod`).

| Licence | Modules | Notes |
|---|---|---|
| MIT | 51 | |
| Apache-2.0 | 24 | 14 modules ship a `NOTICE` file |
| BSD-3-Clause | 18 | includes `golang.org/x/*` and `protobuf`, most with a `PATENTS` grant |
| Apache-2.0 with BSD-3-Clause parts | 7 | OpenTelemetry |
| BSD-2-Clause | 4 | `go-redis`, `xxh3`, `gav1d`, `gopenjpeg` |
| Mixed permissive | 3 | `klauspost/compress`, `go.yaml.in/yaml/v3`, the MCP SDK (moving from MIT to Apache-2.0) |
| ISC | 1 | `coder/websocket` |
| MPL-2.0 | 1 | `hashicorp/golang-lru/v2`, in Core only, through gqlgen's query cache |
| EUPL-1.2 | 1 | `alkem-io/cleverbase-sdk/bindings/go`, in the file binary only |

No Go module in the build is under the GPL, AGPL, LGPL, SSPL or BUSL.

Modules per binary: Core 72, File 85, Collaboration 71, importer 60, `kratos-capture` 42, migrator 40.

Several modules carry third-party material of their own, with notices inside the module: `mgilbir/aster`
(DejaVu, Liberation and Noto Emoji fonts), `mgilbir/forme` and `mgilbir/pdf0` (Unicode data, OFL fonts, W3C
and Apache-2.0 material), `klauspost/compress`, `go-jose`, `prometheus/client_golang`, `gqlparser` and
`golang-lru` (vendored BSD code).

## Where dependencies are fetched from

| What | From |
|---|---|
| Go modules | `proxy.golang.org`, checked against the default checksum database. No `GOPRIVATE`, no `replace`, no vendoring. |
| Module sources | GitHub for 89 modules, `go.googlesource.com` for 11, `gopkg.in` for 1; 9 older modules have no origin recorded in the cache. The vanity paths (`go.uber.org`, `go.yaml.in`, `go.opentelemetry.io`, `google.golang.org`, `cloud.google.com`) resolve to GitHub. |
| Base images | Docker Hub (`golang`, `alpine`, `postgres`) and `gcr.io/distroless`; CI pulls through `mirror.gcr.io`. |
| Native packages | Alpine 3.24 `apk` repositories (file and importer images); Debian `apt` (the PostgreSQL extension image). |

## Native code in the images

**Alpine base (Core, File, Collaboration, importer).** `busybox`, `apk-tools`, `libapk`, `scanelf`,
`ssl_client` and `alpine-baselayout` are GPL-2.0-only; `musl` is MIT; OpenSSL is Apache-2.0. The migration
image is `scratch` and the `kratos-capture` image is distroless, so neither has these.

**libvips and its dependencies (File and importer).** The file binary links `libvips` dynamically. The
runtime layer installs `vips`, `vips-heif`, `vips-jxl` and `vips-poppler`, which bring in:

| Licence | Packages |
|---|---|
| GPL-3.0-or-later | `libimagequant` |
| GPL-2.0-or-later | `poppler`, `poppler-glib`, `fftw-double-libs`, `shared-mime-info` |
| LGPL-3.0-or-later | `libheif` and its codec plugins, `libde265` |
| LGPL-2.1-or-later or LGPL-2.0-or-later | `vips`, `glib`, `cairo`, `pango`, `librsvg`, `gdk-pixbuf`, `fribidi`, `libexif`, `libintl`, `libmount`, `libblkid`, `libseccomp`, `bubblewrap` |
| MPL-2.0 | `nss`, `nspr` |
| Permissive | the rest: `libjxl`, `libdav1d`, `libwebp`, `libjpeg-turbo`, `libpng`, `tiff`, `lcms2`, `openjpeg`, `harfbuzz`, `freetype`, `fontconfig`, `libxml2`, `libcurl` and others |

How these attach matters for what follows:

- `libimagequant` and `fftw` are link-time dependencies of Alpine's `libvips.so` itself. They cannot be
  removed without building libvips ourselves.
- `poppler` is reached only through `vips-poppler`, a separately installed libvips module that adds PDF
  input. See [vips-poppler](#vips-poppler).

**The cleverbase SDK (File).** The Go binding links a prebuilt static library, `libcleverbase_ffi.a`, built
from Rust. The binding is EUPL-1.2 and its repository is public. The Rust crates compiled into the archive
are not listed in the module.

**Fonts.** The file binary embeds Roboto, Noto Emoji and Noto Sans Symbols 2 (OFL-1.1, texts in
`cmd/file/memo-fonts/`). The collaboration binary embeds the whiteboard fonts; their notices are in
`cmd/collaboration/internal/domain/service/whiteboardrender/notices/`.

## Obligations when an image is published

Publishing an image is distribution of everything in it. The obligations fall into three groups.

### 1. Attribution for the Go modules: not met

MIT, BSD, ISC and Apache-2.0 each require the copyright notice and licence text to accompany a binary, and
Apache-2.0 requires the upstream `NOTICE` file as well. MPL-2.0 requires telling recipients that
`golang-lru` is under it and where its source is. OFL-1.1 requires the licence text with the fonts.

None of the images built from the root [Dockerfile](../Dockerfile) carries these today. The whiteboard
notices are copied only by `cmd/collaboration/Dockerfile`, which is not the file the release builds from.

`cmd/tools/gen-notices` produces the bundle for one built binary: it reads the module list the linker
recorded, copies every licence, notice and patent file from the module cache, adds the Go distribution's
and this repository's licence, writes an index, and fails if a module has no licence file. **It is not
called by any image build yet**, so that the first step changes no build output. The follow-up is to run it
in each build stage and copy the result, the whiteboard notices and the font licences to
`/usr/share/licenses/` in each runtime stage.

### 2. GPL and LGPL packages in the Alpine layers: not met

For each GPL or LGPL package in a published image we owe its licence text and a way to obtain the
corresponding source of that exact version. Alpine images generally do not keep licence texts (they are
split into `-doc` packages); the built images were not inspected for this. The usual way to meet the source
obligation is a notice in the image naming the Alpine release and the `aports` commit its packages were
built from, with the base image pinned by digest so that the pointer is exact.

### 3. What the GPL packages mean for our own code

A container image is an aggregate: a GPL package in it does not change the licence of the other programs
in it. Core, Collaboration, the migrator and `kratos-capture` are unaffected beyond group 2.

The file and importer binaries are a narrower case. They load `libvips` (LGPL), and Alpine's `libvips`
links `libimagequant` (GPL-3.0-or-later) and `fftw` (GPL-2.0-or-later). On the Free Software Foundation's
reading, a program that runs with GPL libraries in its process forms one work with them and must be
distributable under GPL-compatible terms; other readings treat the LGPL boundary as sufficient. Taking the
stricter reading, the position is still sound:

- the EUPL-1.2 names GPL v. 2 and v. 3 as compatible licences (Article 5 and its appendix);
- every Go module in those binaries is under a licence compatible with GPL-3.0 (MIT, BSD, ISC, Apache-2.0,
  MPL-2.0, EUPL-1.2);
- our source is public.

So this does not relicense the repository and does not restrict how Alkemio is offered. It means the file
and importer binaries must stay GPL-3.0-compatible: a dependency under an incompatible licence must not be
added to them. The one open point is the cleverbase archive, whose bundled crates are not yet listed.

## vips-poppler

`vips-poppler` is an optional libvips module that lets libvips open a PDF and render a page as an image,
using Poppler (GPL-2.0-or-later). libvips loads it at start-up if it is installed.

What uses it in this repository:

- **Tests:** `internal/adapter/imaging/vips_test.go` asserts that `Process` turns a PDF into a JPEG, and
  `docs/development.md` lists Poppler support as a toolchain requirement.
- **Production code:** no path was found that sends a PDF to libvips on purpose. Upload normalization runs
  only for the types in `file_processing.normalize_image_mimes` (HEIC, HEIF, WebP, PNG, JPEG). PDFs the
  platform produces (memo export, signing) are written by the Go PDF libraries, not by libvips. The image
  loader does not restrict by format, so with the module installed a PDF handed to a measuring or
  downscaling path would be decoded; whether any caller can reach that with a PDF was not traced to the end.

Consequences of removing it: Poppler and `poppler-glib` leave the image, and with them `nss`, `nspr`
and the PDF parser's attack surface. `libimagequant` and `fftw` stay, so the GPL position of section 3 is
unchanged. The PDF case of the imaging test and the toolchain note would go with it. This needs the
remaining callers confirmed first and is not part of this change.

## Backing services

These are run beside the platform, not built into its images. Their licences matter if we redistribute
them or offer them as a hosted service in their own right.

| Service | Licence | Note |
|---|---|---|
| PostgreSQL 18 | PostgreSQL | our extension in `integration/authz/native/` is built against it |
| NATS | Apache-2.0 | |
| Redis | RSALv2 or SSPLv1 from 7.4 | the compose files use the floating tag `redis:7-alpine`; pin what production runs |
| Elasticsearch 9.5 | Elastic's own licence options | restricts offering Elasticsearch itself as a managed service |
| Ory Kratos, Ory Hydra, LiveKit, Caddy | Apache-2.0 | |
| Traefik | MIT | |
| Collabora Online | MPL-2.0 | |
| `lk-jwt-service`, `swarmail` | not verified | |

## Other risks noted

- **The cleverbase archive is opaque.** Neither the licences nor the known vulnerabilities of the crates in
  it are visible to this analysis or to `govulncheck`. A crate list with licences, published with the
  archive, closes both gaps.
- **Young libraries parse untrusted files.** `mgilbir/pdf0`, `forme` and `aster`, the four `go-fast-docs`
  modules and `gen2brain/gav1d` are all below version 1 and handle uploaded documents and images;
  `antst/go-yjs` v0.1.1 is in five of the six binaries. Their licences are permissive. Their maintenance
  and security history were not assessed.
- **No licence gate in CI.** CI runs `govulncheck` and Trivy. Nothing fails when a new dependency arrives
  under a licence that the file and importer binaries cannot take.

## Not covered

- The nested modules `cmd/file/file-service` and `cmd/file/replication` have their own `go.mod`, older
  versions and further dependencies (the NATS server, testcontainers, the Docker client).
- The two `package.json` files (a test harness and an offline tool); neither is shipped.
- The 388 modules that are in the module graph and never compiled.
- The contents of the built images: licence texts present, and the Debian layer of the PostgreSQL image.
