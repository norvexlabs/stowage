# Stowage — design

## 0. Scope

Stowage gives a small container stack a complete packaging and lifecycle: a release pipeline,
three deploy shapes from one set of images, a host daemon and its `<short>-stow` verbs, a Caddy TLS front, a health
gate with A/B rollback, backups, a network override with auto-revert and cloud-config rendering.
Everything project-specific is declared in `stowage.yaml`; nothing in Stowage knows a particular
project. The lifecycle is split into **core** (**C**, built in phases 1–2 — the publisher side,
including signing and the release manifest, is phase 1) and **extensions** (**X**), collected in
[§ 10 Extensions](#10-extensions) so each can be accepted or cut.

Target project shape: one Postgres, one or more backends, one frontend, behind a TLS front that
routes by hostname, then by path prefix. Sessions are the application's cookies; the front does
plain vhost and prefix routing (no sticky routing, no prefix stripped: an app served under a path
knows it from its URL).

Non-goals: generating Helm charts, orchestrating more than one host per Docker/VM install, what a
rotated secret protects (re-encrypting data under a new key is the application's: Stowage rotates
the value and keeps the old one accepted meanwhile), destroying VMs `vm create` did not make (the hypervisor's job), supporting databases other
than Postgres in v1 (the `command` providers leave the door open).

## 1. Roles and artifacts

| Role | Tool | Where it runs |
|---|---|---|
| Publisher | `stowage` — Go, single static binary | developer machine, CI |
| Registry | **the single deployment point**: images, chart, OS bundle, disk images, OpenTofu package, installer, release manifests | any OCI registry |
| Operator | the installer (a Go binary with a terminal UI, carried in an image) + one lifecycle command per shape | the target host / cluster |

Nothing reaches an operator except through the registry. The registry is mandatory.

### Publisher CLI

```
stowage lint                      validate stowage.yaml + the files it names
stowage project-version           the project version and the tag a channel ships it under
stowage changelog [--from V]      the project's changelog sections up to the current version
stowage plan [--channel C]        show the build graph and which nodes are stale
stowage ship [--channel C] [--revision]
stowage build NODE… --out DIR     build parts of a release for another job, writing nothing to the registry
stowage inspect --parts DIR --out DIR   the parts' SBOMs and VEX judgements
stowage ship --parts DIR --expect NODE=DIGEST…   publish what those jobs made
stowage workflow [--check]        write the GitHub Actions workflows that do so
stowage verify [--channel C] [<version>]
stowage promote <version> --from C --to C
stowage yank <version> --reason TEXT [--channel C]
stowage prune --channel C [<version>]   mutable channels only
stowage releases [--channel C]    list from release manifests
stowage lock [--update]           pin the stowage version into stowage.lock
stowage hook post-commit          ship when the project version moved (wired by `stowage hook install`)
```

## 2. The project format — `stowage.yaml`

Full examples: [full](../examples/full/stowage.yaml) (every key),
[minimal](../examples/minimal/stowage.yaml). Top-level keys:

| Key | Purpose |
|---|---|
| `apiVersion` | `stowage/v1` — format version (§ 3.3) |
| `name` | drives every derived name: images `<name>-<svc>`, `/etc/<name>`, `/run/<name>`, systemd `<name>-*`, `<short>-stow`, charts `charts/<name>-<channel>` |
| `stowage.requires` | accepted Stowage range (SemVer comparators, all holding), read before the rest of the spec and enforced by every command and on the lock; exact version in `stowage.lock` |
| `version`, `changelog`, `channels` | § 3 |
| `registry` | prefix, pull credentials (baked into the installer), push auth |
| `images` | build table: `context`/`dockerfile`/`target`/`args`/`add_hosts`/`network`/`contexts`/`inputs`, or `ref` for a pinned upstream image |
| `stack.compose` | **the single service definition**, no `build:` (lint-enforced); `extends` within the file, `profiles:` only those an input turns on, no `ports:` of its own nor `network_mode: host` (`services.<name>.host_network` asks for the host's network) on the VM |
| `front` | optional (absent or empty: no front, the `l4` routes alone); TLS modes offered, hostname (and path prefix) → upstream routes, header stripping, forward auth, a source allowlist, client certificates and a login per route, which route is the portal, the CA published to the stack, the project's default host ports; with an `l4` route the front terminates TLS for, no route and no portal are needed: the front's sites then exist to hold the L4 domains' certificates |
| `l4` | host ports published to a service as they are (TCP or UDP), beside the front; the input holding the address clients dial; the input holding the sources the VM lets reach it; the advanced input holding the host address the port is bound to; or, with `tls`, a TCP port the front terminates TLS on for a domain, the stream passed on in plaintext |
| `health` | readiness probe (provider) used by every consumer: compose healthcheck, health gate, install wait |
| `database` | optional: engine, service, db name, migration and app roles, schema-compat provider; without it, no backup, `data.reset`, `reset-db`, restore or schema check |
| `data` | persistent volumes with owner uid, which ones `reset-db` wipes |
| `inputs` | what the installer asks: key, prompt, default, secret, required, which shapes, the compose profile it turns on |
| `secrets` | generated once: key + generator (`hex32`, `pass18`, …) |
| `safe_defaults` | values the compose template defaults to; only the installer's loopback mode relaxes them |
| `hooks` | the only application code: `provision`, `maintenance` |
| `backup` | provider + profiles + the volumes archived beside the dump |
| `extensions` | the apps an install can be pointed at: name, the optional input holding the endpoint (empty: off), an optional secret input for its key, the tip's prompt |
| `endpoint` | the route that is this project's endpoint when another project uses it as an extension |
| `shapes` | per-shape settings: `docker`, `kubernetes.chart`, `kairos.{base,kairos_init,disk_formats,cloud_publish,health_gate,host_api,size}` |

Lint rules (`stowage lint`): compose has no `build:` and no `name:`; every service image is
`${STOWAGE_IMAGE_<KEY>}` for an `images` key (no literal image: the registry is the single
deployment point); every `${VAR}` without a default is an input, a secret, a safe default, a route
domain or a Stowage-provided variable (`${VAR:-x}` is an optional tunable); every input is consumed
by compose, a route or the `env` of the provision hook or a `command` provider (a
Kubernetes-only input is the chart's); that `env` names only inputs, secrets and safe defaults; every `safe_defaults` key appears in compose as
`${KEY:-<value>}`; routes, the portal, the health and database services resolve to compose
services; L4 routes resolve to compose services and take no port the front publishes by default
over TCP (nor 80 while `acme` is offered); a service publishes no port of its own (an error
with a `kairos` shape, a warning on `docker`); every compose profile is one an input turns on;
image refs are pinned by digest; the current version validates under the scheme and has a
changelog section; every built image starts from base images pinned by digest; spec paths are
relative and stay inside the project. Each rule is held by a case in the tables of
`internal/lint/lint_test.go`.

Variables Stowage provides on every shape (the `STOWAGE_` prefix is reserved):
`STOWAGE_IMAGE_<KEY>` (the image's pinned reference; key upper-cased, `-` → `_`),
`STOWAGE_URL_<ROUTE>` (the route's public URL: `https://<domain>` behind TLS,
`http://<address>:<port>` in loopback mode — projects read it rather than assembling URLs),
`STOWAGE_NAME`, `STOWAGE_PROJECT_VERSION`, `STOWAGE_REVISION`, `STOWAGE_LOOPBACK_ADDRESS`, and on
Docker and the VM `STOWAGE_L4_<ROUTE>` (an L4 route's `<address>:<port>`, from its address input)
and `STOWAGE_INPUT_FILE_<KEY>` (a file input's file).

A file input records `stowage-file:` and the base64 of its content in `.env`, not a file beside it (the prefix, because base64 alone cannot tell a file from a text that reads as base64): one line goes
unchanged through re-runs, upgrades, rollbacks, `secrets export` and the VM's seed, so no path needs its own carrying, and the 64 KiB a value may hold bounds it at 48000 bytes of
content. Each start writes the file from that value. The path holds the value's digest because a
service's container keeps the inode it was made with: a new path is what makes compose recreate the
services mounting it, and the old file stays until the stack started on the new one, as a container
restarting before that still needs it. The path is relative because compose resolves it against the
project directory, so a moved install keeps working. A provision hook naming a file input
gets the same file at a fixed path, which its variable holds: its container is made anew each run,
so the digest has no work to do there, and the install's relative path means nothing inside it. The
run writes the file itself, as `provision` has no start to. An
`advanced` one left alone records nothing and has its file all the same, empty, so a mount never depends
on an answer. The file is 0644 in a 0700 directory rather
than 0600: the installer cannot know the uid a container runs as, and only that directory's
owner and the container it is mounted in reach the file.
Service names starting `stowage-` are Stowage's: the front is the `stowage-front` service, added
beside the project's compose file.

### 2.1 One pattern for everything project-specific

Every concern that varies between projects is `{ provider: <name>, …config }`, with built-in
providers and a **`command`** provider as the escape hatch. Where a concern can be left out, the
first provider listed is its default (version source `changelog`, scheme `calver`, changelog
`keepachangelog`, signing `none`); the others — registry auth, health, schema compat — name their
provider explicitly. Stowage core never interprets project semantics beyond the provider
contract.

| Concern | Contract | Built-in providers (default first) |
|---|---|---|
| version source | → one string | `changelog`, `file`, `git-tag`, `command` |
| version scheme | validate · compare(a,b) · optional commit guard (a version is its own tag) | `calver`, `semver`, `regex` |
| changelog | version → section text | `keepachangelog`, `dir-per-version`, `command` |
| channels | tag template · mutability · `latest` | declared list, at least one (typically `stable` + `dev`) |
| registry auth | pull / push credentials (standard registry login only — no client certificates) | `token` (account + API key/token as password), `docker-config`, `none` |
| signing | sign a digest · verify a digest | `none` (default), `cosign-key` (file / env / `hashivault://` / cloud KMS URI), `cosign-keyless` (a GitHub release workflow's identity) |
| health | ready yes/no + reason | `http-json`, `http-status`, `command` |
| schema compat | current schema version · barrier after v? · reads-newer? · baseline (`sql`) | `sql`, `command`, `none` |
| provision | the keys its `env` declares (plus Stowage's values and what it returned before) in → `KEY=VALUE` out, idempotent, resumable | `container` |
| secrets sealing | per shape | `env-file` (Docker), `k8s-secret` / `existing-secret` (K8s), `env-file` on the persistent partition (VM) |
| backup | dump · restore · list · verify | `pg-age-rclone`, `volumes-age-rclone`, `command` |
| TLS | certificate source | `acme`, `dns-cloudflare`, `byo`, `internal`, `none` |

**`command` contract**: an executable (or `{image, cmd}` for runtime hooks) receives a JSON request
on stdin (`{"op": "...", ...}`), writes a JSON answer on stdout, exits 0 on success, 2 on "no
answer" (treated as unknown, never as a negative), anything else on error. It runs in its own
session with no controlling terminal (so it cannot prompt), under a timeout (`timeout_s`, default
30); whatever it leaves running is killed once it has answered, an interrupt to Stowage kills it,
and Ctrl-Z stops and resumes it with Stowage. `scheme.validate` must answer `{"valid": bool}`:
a version check that did not run never passes. One contract, every
concern. Example ops: `version.get`, `scheme.compare`, `changelog.section`, `schema.current`,
`schema.barrier_after`, `schema.reads_newer`.

## 3. Versioning — three independent axes

### 3.1 Project version — opaque to Stowage

The project owns its version and how it is spelled. Stowage asks the **scheme** provider to
validate it and order two versions — nothing more; the version itself is its tag, so it must be a
legal OCI tag. CalVer `YYYY.M.MICRO`
taken from the first `## [x]` heading of `CHANGELOG.md`, with the "month must be the current UTC
month" commit guard, is **one project's configuration** (see `examples/full`), not Stowage
behaviour.

- `calver`: `format` (`YYYY.M.MICRO`, `YY.MM.MICRO`, …), `month_guard`.
- `semver`: SemVer 2.0 ordering, pre-release honoured.
- `regex`: a pattern with named groups + an ordering key list (`[major:int, minor:int, label:str]`).

Helm needs a SemVer chart `version` that orders a channel's releases. Stowage never derives it
from the project version (a revision has no SemVer precedence, and a scheme need not be SemVer):
each channel publishes its own chart repository (`charts/<name>-<channel>`, keyed by the channel
name alone), and a release's chart version is
`0.<release_seq>.0`, `release_seq` numbering the channel's releases in publication order. The
project version is the chart's `appVersion`, and `<short>-stow k8s` resolves versions through the
release manifests.

The chart stays the project's: Stowage packages it (in-process, as `helm package` would, with
Helm's own `.helmignore` rules, and without the helm binary or the Kubernetes client libraries a
helm SDK import brings) and appends one values block, `stowage:` — the registry prefix, the
release's identity, every image by digest and the trusted public keys. Images by digest, never
by tag: the signed release manifest pins the chart's digest and the chart pins the images', so
an install verifies the whole release from one signature, and a tag moved in the registry cannot
change what runs. The registry stays a value, so an operator mirroring the release points the
chart at the mirror without repackaging it. The block is appended as text and the result is
checked to read as the chart's values plus the block alone, so the project's `values.yaml` is
published byte for byte. The packaged chart has no timestamp: like the installer, it is made
again from the published manifest on every re-ship and compared by digest.

A chart version is a release number, and the chart repository holds only versions a release
manifest names. The chart is pushed and signed by digest with the other artifacts, but its
version tag moves only once the manifest naming it is written: a publication that fails earlier
leaves a signed, untagged digest and no version. A mutable release rebuilt with new content takes
a new number, so the build it replaces leaves a version no manifest names; every mutable `ship`
and `prune` sweeps the channel's chart versions that no manifest of the channel nor its pointer
names, once the channel settled (the pointer may still hold a rewritten manifest, whose chart it
offers). The sweep also catches what a stopped run left. It lists the chart tags before reading
the manifests, so a version tagged meanwhile always has its manifest seen; it deletes only tags of
the chart-version form (a signature's fallback tag lives in the same repository), and nothing at
all when a manifest cannot be read, since that release's chart cannot be told unnamed. A
registry refusing a deletion is a warning: the release is complete. An immutable channel is never swept: it never rebuilds, so it
never leaves one. This does not make the highest version the channel's offer: a yank deletes
nothing (chart included), and a mutable rebuild of an older version takes the highest number.
The manifests are the offer, and `<short>-stow k8s` installs the version a release names.

### 3.2 Stowage version — the tool and its runtime

"Stowage version" covers the CLI **and every runtime piece it puts on a target**: the installer
and `<short>-stow` (with the host daemon, the health gate and the VM verbs inside it), the Caddy
front, the backup runner, the volume helper and the VM bundle's recipe. All of them are in the
`stowage` binary: the installer's executable (`stowage-install`, linux/amd64) is embedded, and the
front, the backup runner, the volume helper and the OS bundle are recipes (Dockerfiles, bases pinned by digest) that `ship` builds into
each project's own registry. There is **no Stowage registry**: an install pulls from the project
registry only, and the recipe's bytes are each piece's inputs, so one `stowage` version fixes them
all.

A project pins a range in `stowage.yaml` (`stowage.requires: ">=1.0 <2"`) and the exact version in a
committed **`stowage.lock`**:

```yaml
stowage: 1.4.2
```

`stowage lock` writes it, `stowage lock --update` moves it; the diff is reviewable and a rebuild is
reproducible. `ship` and `promote` refuse a `stowage` of another version than the lock's, or a
project without one: a newer publisher would otherwise publish a changed installer and front
silently, and only the lock's diff makes that a reviewed change. The range is checked before the
spec is decoded: an older `stowage` would otherwise stop on a key it does not know, where the range
says which `stowage` to run.

### 3.3 Format versions

`apiVersion: stowage/v1` (spec) and `schemaVersion: 2` (release manifest) move only on a breaking
change. A consumer that meets an unknown major refuses with an actionable error ("this release needs
installer ≥ 2 — re-run the bootstrap one-liner" / "upgrade `<short>-stow` first").

Within a schema, **readers test named features, never versions**, in both directions. A reader
offers what it has (`capabilities`: `stowage capabilities`, `describe`, the seed); a release
requires what its reader needs (`needs`, in the manifest's envelope). The envelope —
`schemaVersion`, `needs`, `stowage_version` — is decoded first and leniently, so a reader older
than the release still reads it and refuses before the strict body (exit 3), naming the feature
and the Stowage that published it; it is frozen, and changes only with the media type. The
refusal is the reader's, never a consumer's: the operator's `stowage`, an installer reading the
next release, the provider and stowage-deploy all reach a release through Stowage, so one check
serves them, the `stowage` run by hand included. A tool that is not release-specific is pinned
by its own ecosystem's lock (`stowage.lock` for the publisher, OpenTofu's `required_version` and
`.terraform.lock.hcl`), never by a file of ours. Precedents: ZFS feature flags, git's
`repositoryformatversion` and `extensions.*`, go.mod's `go` line; Kubernetes' version skew for the
consumers, which read machine formats N and N-1. The envelope is read before any signature is
checked: a manifest pushed without the release key fails a read that meets it (closed, as a
manifest that does not decode does: it could be the release asked), and the Stowage its hint
names is only of a release's form, unverified; the release read is always the signed one.

### 3.4 Release identity = project version + package revision

Every channel writes into the same repositories, so no tag one channel can write may be a tag
another channel can write, nor — for any version — a channel pointer tag: lint checks the
channels' templates against each other for the current version, and `ship` for the version it
publishes (`v{v}` / `v{v}-dev`
is safe under CalVer; under SemVer a suffix such as `{v}-beta` collides with pre-releases, a
prefix such as `beta-{v}` does not).

Repackaging the same project version with a new Stowage runtime (a `<short>-stow` fix, a base-OS CVE) is a
new **revision**. Tag `{v}` for revision 1, `{v}-r{N}` afterwards (the channel's tag template decides
the spelling). Order is `(scheme order of project version, revision)`. A stable tag stays immutable (it never names other content; `prune --keep N`, the channel's retention, deletes it whole once N later releases exist);
a revision is how a stable release receives a runtime fix without lying about the app version.

### 3.5 What the operator sees

- **Changelog**: the project's sections between the running and the target version (project
  changelog provider) **plus** a **Platform** block listing Stowage runtime changes between the two
  releases' `stowage_version`s (Stowage's own changelog, embedded in the manifest at ship time). One
  read, both stories; the operator never needs to know they are versioned separately.
- **Status**: `<project> <v> (rev N) · stowage <x.y.z>` on every shape. The VM keeps both in
  `/etc/<name>/release.json`.

## 4. Idempotent build graph

```
images ──► os-bundle ──► disk images
   │           │
   └──► chart  └──► installer ──► release manifest ──► channel pointer
                                        ▲
opentofu ───────────────────────────────┘
```

The `opentofu` node (a project that declares `opentofu`) is the OpenTofu package: its inputs are
the files packaged (each path, mode and content hash, and their count), each `opentofu.modules`
reference (pinned by digest, so the reference is the content) and the package format
(`tofupkg.Format`, which moves when the way a package is made changes). It reads nothing of the
release — no version, revision or channel — so a promotion or a version bump with the same files
re-tags it. It is an input of the release alone, whose artifact names it (the
`dev.stowage.opentofu` annotation): the installer carries the release manifest, which never
names it.

Each node has an **inputs digest**: a content hash of its declared paths (working tree, so an
uncommitted edit counts; for an image, its `.dockerignore` applied exactly as docker applies it;
`.git` is never read, so inside a build context it must be excluded by `.dockerignore`, which lint
enforces) + dockerfile + target + build args + added hosts + a build network other than BuildKit's
default (each entered only when set, so an image naming neither keeps the digest it has without
them) + each named build context (`contexts`: its name, its path and its tree less its OWN
`.dockerignore`, which is what BuildKit applies to a named context — the main context's file
never reaches it; whole whatever `inputs` narrows the main context to, since a named context is
the source a stage reads by name, so all it sends is the build's), and for the nodes that carry
Stowage's runtime
(chart, OS bundle, disks, installer, release), the `stowage.lock` version. Base images enter through the Dockerfile's bytes: lint requires every
`FROM` to be pinned by digest, so a base-image update is a Dockerfile change and reaches the
digest (an unpinned base would change without one). The project version enters an image's digest
only when its Dockerfile
declares `ARG STOWAGE_PROJECT_VERSION` (Stowage then passes it); every other image is re-tagged on
a version bump. The revision enters every artifact that embeds it (chart, OS bundle, installer,
release manifest), the channel every one but the OS bundle, never an image. The installer's inputs also hold its
executable and the pull account baked into it. The digest is stored as annotation `dev.stowage.inputs` on the
pushed artifact.

- `stowage ship` skips a node whose tag already carries the same inputs digest; it rebuilds only
  stale nodes and their dependents. An image whose own inputs did not change is **re-tagged**, not
  rebuilt.
- On an **immutable** channel, a changed digest under an existing tag is refused. If only the runtime
  moved, `ship --revision` publishes `{v}-r{N}`. Mutable channels (a `-dev` channel) overwrite.
- `verify`: every ref of the release manifest exists, and each floating tag (`latest`, the channel
  pointer) is digest-equal to its target — an existence check alone would pass on the previous
  build.
- **A ship may be split over jobs**: some build (`build`), one reads the built content (`inspect`), the last
  publishes and signs (`ship --parts`). Three trust levels: project code runs with a read-only token,
  parsers of built content too, and the job that writes and signs runs neither. All three run the same plan from the same
  commit, so a part is taken for its node's inputs digest, never for its name. What carries a part is
  not trusted (any job of a GitHub run can replace an artifact): it is named by the SHA-256 of its `part.json`,
  which lists every file's, and that digest travels as its job's output. The jobs that build read the
  parts through an overlay of the registry that refuses any write.
- **The GitHub workflow is generated** (`stowage workflow`), from the same list of nodes a split ship
  takes, one static job per node: a matrix's jobs share one output. An identity names one workflow file, so
  `promote` and `yank` are in it too. The channel's pointer still moves in the job that publishes,
  after its own `verify`: a read-only job between would need a second job that writes and signs. The read-only
  `verify` follows, and the scheduled one repeats it for every release.
- **A ship first opens an upload to each repository it writes**, and gives it up: an account refused on one is
  told so before a build, every such repository at once.
- Every image is planned before anything is written, so a refusal leaves the registry untouched.
- Builds and mirrors are pushed by digest, untagged, before any tag moves; a failed build or an
  interrupt leaves every tag as it was.
- The channel pointer moves **last**, only after `verify`, and never backwards to an earlier
  release or to a yanked one; when it falls back (yank, prune) it goes to the latest release that
  is not yanked **and** verifies. The installer's `:latest` follows the pointer of the channel
  that sets `latest`: `ship`, `yank` and `prune` end by settling it from the final pointer — the
  pointer's installer when its release is offered and complete, none without a pointer — and
  finish a yank or prune that stopped early (a pointer on a release no longer offered moves
  back); `verify` of that channel compares its digest with the pointer's installer.
- The installer image is made in process, without a timestamp: the same release makes the same
  digest, so a re-ship writes nothing and a lost installer tag is put back; on an immutable
  channel an installer that would differ is refused like an image. It carries the release
  manifest, so it embeds outputs no inputs digest covers (image digests, `release_seq`, date):
  it has no `dev.stowage.inputs` annotation and is never kept on its inputs — ship makes it again
  from the manifest and compares digests. Its node's digest still enters the release's.
- The installer image is one OCI index of an image per platform (linux/amd64, linux/arm64,
  darwin/amd64, darwin/arm64), each still one layer of one file, so a client without Docker (the
  OpenTofu provider) pulls its own platform's image and runs it natively; one repository, one
  digest in the release manifest — no format change of the manifest, as the index pins each image.
  Every image is signed and attested on its own digest, so one checks alone; the index carries
  the target's SBOM, so a reader of the manifest's digest audits what a target runs. A target
  stays linux/amd64 (the release's images are built for it): an index makes a Docker host or a
  kubelet pick its own platform's image, so the installer refuses its target verbs off
  linux/amd64, and a Job running it names its linux/amd64 image by digest (read from the index
  with the install's pull account) and selects linux/amd64 nodes (`kubernetes.io/os`,
  `kubernetes.io/arch`): the image is the target's, and so are the release's images the hook
  runs, so a pod on another node could not start; a cluster without such a node leaves it
  pending, and the hook's refusal names the selector. `stowage` embeds the four executables gzip-compressed (~11 MB
  each, ~30 MB raw) with each one's sha256 and size recorded by the build: the CLI stays about 70 MB rather
  than 145 MB, `plan` hashes nothing, and `ship` streams each, checked against its recorded sha256 and size as it
  is read (its size is the recorded one, read without it): once before anything is built, then each image's layer is made from a stream, one
  platform at a time, so no executable is kept (an installer index made once keeps its digests
  alone). gzip over zstd: the standard library reads it and the build image
  has it, for 2 MB more per platform. The installer node's inputs are every executable's recorded
  sha256; the OS bundle's the linux/amd64 one's alone. Removing an index, in any repository (an
  installer's, a mirrored multi-platform image's), removes after it each manifest it names that
  no other tag holds, directly or through another index a tag holds (a registry such as zot
  refuses to delete a manifest an index names), each marked held first, so a removal stopped
  between leaves them to the next sweep; the sweep judges what a tag holds by the same rule (a
  held mark holds what its index names while the index is there, never its own manifest), and a
  removal goes in rounds: every index of the round first, then what they named, judged against
  the tags left, so a manifest two removed indexes name goes once, after both, and one an index
  outside the run names stays. The tags are read once per removal (per repository in a sweep),
  and each manifest is visited once. A mirror export reads the referrers of the
  installer index's images alone: no other artifact's index signs its images on their own.
- Images are built for `linux/amd64`, and the platform is one of an image's inputs: an image built
  elsewhere is never kept or re-tagged in its place. Multi-platform builds are a later step.
- `promote` publishes a release on another channel by re-tagging only: it runs `ship` for the
  target channel with building forbidden, so every image must be found with the same inputs (the
  tree is checked out at that version), and before anything is written the tree's release inputs
  for the source channel must equal the source release's — images, compose, spec, changelog,
  `stowage.lock`, the installer executable and the baked pull account exactly as published.
- A published release on an immutable channel is never republished with other artifacts: if an
  image would have to be rebuilt (registry retention removed it), ship refuses and asks for a new
  revision.
- Re-shipping a yanked release fails: it is not offered again; a fix is a new revision. The channel
  never moves forward to it; a pointer an interrupted yank left on it moves back.
- **One publisher at a time per project.** A registry offers no compare-and-swap, so two
  concurrent ships could claim the same `release_seq` or race on a new tag; CI serialises
  publication (one concurrency group per project), and `stowage hook post-commit` takes a lock.
- An image tag with no release manifest under the same tag (a publication interrupted after
  tagging) is replaced even on an immutable channel: nothing was published under it.
- Deletion (`prune`, a pointer with no release left) is by tag: one digest carries the tags of
  several channels. A registry that deletes no tag alone (ghcr deletes nothing through the
  distribution API) has a manifest deleted by digest, through the `registry.delete` provider
  (`oci`, `github`), only when no other tag holds it; a tag another one shares (the pointer on a
  pruned release, `:latest` on its installer) is retired instead, as is a floating tag (`:latest`,
  `latest-<format>`): moved onto a retired artifact (one manifest per repository) that the
  registry client reads as absent, so every reader does. A floating tag's manifest is never
  deleted by digest when it is retired, since a release's own tag or another channel's disk set
  may name it; the disk cleanup, which knows the sets, removes a disk none keeps. Before a tag
  another one shares (or the installer's `:latest`) is retired, its content is tagged
  `held-<12 hex digits of its digest>`: the registry, not a run's memory, records what waits for
  its other tags to move, so a run stopped between the retirement and its sweep loses nothing.
  A ship or a yank ends by deleting by digest the content the marks it made name that no other
  tag holds; a prune does so for every mark, a stopped run's included (a mark never counts as a
  holder), so a pruned release is not left pullable by digest. Only a prune judges another run's
  marks: a ship sweeping them could delete content a concurrent ship is about to tag again. No
  channel name, template or release tag may start with `held-`, or it would read as a mark.
  A retired floating tag is deleted once the registry deletes tags alone; another retired tag
  stays. A mutable release shipped over a build that had an image key, installer or OS bundle it
  lacks untags those (their content marked held) before its manifest is written: once it is,
  no later ship or prune of the tag would name them.
- **Disk sets.** A disk set is several GB a release, while most releases move only the OS bundle
  and the images: `ship` publishes disks only with `--disks`, the publisher's call (the post-commit
  hook passes it from the hook's own flag or the commit's environment), or with every ship when
  the spec says `shapes.kairos.disks: always` — a publisher-only key, dropped from the runtime
  view (`RuntimeView`, which the bundle view copies from) so it enters no inputs digest. The
  decision is shown where it is made: the ship's summary says per shape what the release can
  install, and for kairos whether `vm create` boots its own disks, its channel's, or is refused,
  with the ship that fixes it. A release without disks
  records the set its installs boot (`boot_disks`: the channel's, the newest release's that
  published disks, with the stowage that published them); `vm create` boots it and the VM's first
  boot writes the requested release's OS bundle and reboots into it before installing, so a VM
  always comes up on the release asked for. That release is the first install's one decider: an
  operator's `install` on the VM before the switch is refused, since it would run the OS's own
  installer and install the OS's release, which the switch's reboot then contradicts. After a
  fallback the VM runs the passive system with the failed release in the active slot; `upgrade`
  to the running release rewrites the active slot, the one way to clear it short of a newer
  release. A disk download resumes a cut stream with ranged requests against the blob's digest,
  verifying the digest and size itself (go-containerregistry's own reader checks only a whole
  stream), bounded by attempts in a row that bring no new byte, so a slow transfer always ends. The channel's set is a signed record in the disk
  repository (`set-<channel>`), written only by a ship that published disks once its channel
  points at it — never inferred from the releases, so a yank, a prune or a promotion cannot make
  two commands disagree about it. That ship then removes the disks the channel's releases name
  that no channel's record holds: one set per channel, and a disk no manifest names (another
  ship's in flight) never touched. A disk-less ship, a yank or a prune moves, rewrites or deletes
  no disk tag; `latest-<fmt>` follows the latest channel's record. A cleanup failing after the release is out is
  reported apart (exit 3), so the release is never shipped again.
- The OS bundle names no channel: its OS version is the release's version and revision, and it
  preloads each image as an OCI layout archive named by the image's digest
  (`<repo>:sha256-<hex>`), so a promotion re-tags it and its disks instead of rebuilding a
  multi-gigabyte image. It is kept on its node's inputs **and** the digests of the images it
  preloads (an image rebuilt with the same inputs is another image); each disk is kept on the
  bundle's digest, its format, the disk recipe and its layer's form (its compression, the annotations it carries), so a format added
  makes that disk alone. A disk's layer is its file compressed with zstd, every format alike (a
  raw or fixed VHD disk is mostly unallocated space: −66 %; the others −1 to −3 %), annotated
  with the file's own digest: a reader decompresses it as a stream into the file and checks that
  digest, the compressed one being checked as it is read. A disk goes up by chunks, resumed from the
  registry's acknowledged range after a failure and failed when no byte is acknowledged for a
  bounded time: a multi-GB stream restarted from zero on each drop, or stalled without a word, never
  finishes on a lossy link. The bound counts acknowledged bytes, not bytes sent (a link that drops
  everything still takes a socket buffer's worth on each attempt), so chunks are small enough to be
  acknowledged within it down to a few KB/s; the sessions are capped, as a registry that keeps
  losing the upload acknowledges the same bytes again. A chunk refused for its size (a 413 or 416
  the session survives at the acknowledged offset: a proxy capping a request's body answers it,
  ghcr.io at 4 MiB) is a ceiling, not a lost session: the chunk is halved and the ceiling held for
  the client's later chunks to that registry (a cap on a request's body is the registry's, whatever
  the repository), so the first disk pays the refused bodies and the others none. Where a 416 names in
  its `Range` the bytes held (ghcr.io), the size alone was refused, and small chunks cost a round trip
  each (3.7 MiB/s measured there on 2026-12-26 where one request went three times as fast): the blob
  goes up in one request with no range, as every other client sends it, and the client's later ones
  too; once such a request fails, by chunks, resumed, for good. The
  bytes the refusal's own `Range` says are held, else the session's status (`GET`), classify, once, every 413 and 416 but one to a disk's first chunk or
  one naming a refusal: at the acknowledged offset it is a size (so is a 413 it cannot answer),
  elsewhere it is followed, a session the registry no longer knows (or one claiming bytes never
  sent) is lost, and a 416 it cannot answer is a size too (ghcr.io serves no status: it sends the `GET` to
  a page of its web site that answers 404, which says nothing of the session, still held there): left alone, each disk would climb back
  and pay it again. The ceiling is a guess either way, so it recovers: after a few chunks taken
  whole at it, it rises halfway to the smallest chunk refused, never to it, while that gap is over
  the least chunk — a transient refusal climbs back to near the chunk refused, a real cap is
  bisected to just under it, a few refused bodies in all. The smallest chunk refused is a registry
  without chunks only before the disk's upload had a whole chunk that large acknowledged; after, the
  registry took one, so it is retried, a bounded number of times (a registry refusing a short last
  chunk on every attempt would otherwise run to the stall bound), then the blob goes in one stream
  — from the first byte: the distribution API's only way on from an offset is the session's own
  chunks, which that registry refuses. A refusal naming the push itself (`DENIED`, …) stays final
  whatever its status. Past
  the session cap, or for a registry without chunked uploads, the blob goes up in one stream. Both
  are planned once the images are pushed by digest — still before any tag moves; on an immutable
  channel the images are then all kept, so a refusal still writes nothing.
- Floating tags follow the channel that sets latest and are re-tagged in place: the installer's
  `:latest` its pointer, each disk's `latest-<fmt>` its disk set; a format the set lacks loses its
  tag.
- `stowage hook post-commit`: version moved forward between `HEAD~1` and `HEAD` (both read from the
  commits, ordered by the scheme) → detached `ship` under a lock, logged per version; skipped
  during rebase/merge/cherry-pick/revert, on a merge commit or a cherry-pick (its first parent
  is not the history the release follows) and on an amend of a commit already at that version
  (its ship was started). The detection is synchronous and instant, so a commit never waits for
  or fails on its release; the ship outlives the terminal (its own session). The lock, the logs
  and the checkouts live in the git common directory: never in the working tree, one lock across
  linked worktrees; a later hook ship waits for the running one rather than being dropped. A
  `git-tag` or `command` version source does not move with a commit, so its project ships with
  `stowage ship`. The ship runs in a detached checkout of the commit, so the release is that
  commit whatever happens to the working tree meanwhile; a relative signing key is read from the
  project directory, since a key file is never committed. An image's declared untracked files
  (`images.<key>.untracked`: a build input the commit cannot record, such as a binary made on
  another OS) are the one exception to the checkout: taken from the working tree by the
  synchronous step, at the commit, and staged in the git common directory, then copied into the
  checkout — never read when a queued ship starts, as the working tree may hold the next
  release's by then. Each enters the image's inputs digest by its SHA-256 and mode, so the release says
  what it was built with; whether the file matches the release stays the project's build's to
  check. Git runs without the hook's `GIT_*`
  variables, which describe the commit in progress, not the repository layout `-C` finds.

## 5. Registry layout and release manifest

```
# <tag> = channel template applied to the version (+ -r<N> for revisions)
<prefix>/<name>-<svc>:<tag>                 app images
<prefix>/<name>-front:<tag>                 the front (Caddy), built by ship from Stowage's recipe
<prefix>/<name>-backup:<tag>                the VM's backup runner, built by ship from Stowage's recipe
<prefix>/<name>-chown:<tag>                 the volume helper, built by ship from Stowage's recipe
<prefix>/<name>-os:<tag>                    Kairos OS bundle (project images preloaded + VM runtime)
<prefix>/<name>-disk:<tag>-<fmt>            installer disk images (+ latest-<fmt>)
<prefix>/<name>-opentofu:<tag>              OpenTofu package (an OpenTofu module package: the project's roots, one zip)
<prefix>/charts/<name>-<channel>:0.<seq>.0  Helm chart (OCI), one repository per channel
<prefix>/<name>-installer:<tag>, :latest    installer image (all three shapes): an index, one image per platform
<prefix>/<name>-release:<tag>               release manifest
<prefix>/<name>-release:<channel>           channel pointer (stable, dev, …)
```

The release manifest is an OCI artifact, media type `application/vnd.stowage.release.v1+json`:

```json
{
  "schemaVersion": 2,
  "name": "atlas",
  "short_name": "atlas",
  "project_version": "2026.10.25",
  "revision": 1,
  "release_seq": 412,
  "channel": "stable",
  "tag": "2026.10.25",
  "date": "2026-10-08T12:00:00Z",
  "inputs": "sha256:…",
  "scheme": { "provider": "calver", "format": "YYYY.M.MICRO" },
  "stowage_version": "1.4.2",
  "artifacts": {
    "images": { "admin-api": "sha256:…", "proxy": "sha256:…", "front": "sha256:…" }, // + the front
    "manifests": { "admin-api": "sha256:…", "proxy": "sha256:…", "front": "sha256:…" }, // linux/amd64 manifest digests
    "configs": { "admin-api": "sha256:…", "proxy": "sha256:…", "front": "sha256:…" },   // linux/amd64 config digests
    // an offline install accepts a loaded image whose ID is its image, manifest or config digest,
    // or one that runs what the config named here runs (the payload carries each: an archive a
    // classic image store saved gets a manifest, so an ID, of its own in a containerd one)
    "os": "sha256:…",
    "disks": { "qcow2": "sha256:…" },
    "chart": { "repository": "charts/atlas-stable", "version": "0.412.0", "digest": "sha256:…" },
    "installer": "sha256:…"
  },
  "changelog": { "project": "…markdown section…", "platform": "…stowage section(s)…" },
  "yanked": null,
  "compat": {
    "schema_version": 23,
    "rollback_barrier": false,
    "reads_newer_schema": true,
    "min_upgrade_from": null
  }
}
```

The manifest's JSON fields are frozen for `schemaVersion` 2: every installer decodes it strictly,
so a field an older one does not know makes it refuse the release, and an install it made could
never read an upgrade. A record a later Stowage adds goes in the release artifact's OCI manifest
annotations instead, which the same signature covers (its subject is that manifest's digest) and
an older installer ignores: `dev.stowage.opentofu`, the OpenTofu package's digest for a project
that declares `opentofu` (absent otherwise). A change no older installer may ignore adds a feature
name to `needs` (§ 3.3), or raises `schemaVersion` when the envelope itself changes.

A release shipped without disks records `"boot_disks": {"release": "<tag>", "stowage_version":
"…", "disks": {…}}` in their place: the disk set its installs boot.

A ship asks the changelog provider for the version's section once, as it builds the graph: the
manifest's `changelog.project` and the OS bundle's `<short>-stow` record the text the inputs
digests hashed, which a `command` provider answering otherwise on a later call cannot change.

`ship` fills `images`, `installer`, `chart`, `os`, `disks` and `boot_disks` today (and the
`dev.stowage.opentofu` annotation); the Platform changelog and
`compat` are filled as their phases land (§ 11), and a consumer must treat a missing one as "not
published". `release_seq` is claimed from a per-channel record (`<prefix>/<name>-release-seq:<channel>`)
before the release is written, so a number is never handed out twice — not after a prune, not
for a mutable tag rebuilt with new content, which gets a new number; a failed publication leaves a
gap. Consumers and chart versions can therefore order by it.

The installer carries its release's manifest (§ 6, the payload) less two fields: `installer`,
which names the installer itself, and `yanked`, which a consumer reads from the registry — a yank
rewrites the manifest and never the installer. The installer is built after the release's number
is claimed and before the manifest is written.

Every consumer reads this one document — `<short>-stow updates` /
`upgrade` on every shape, the Kubernetes lifecycle, the application's own "update available" banner. Consumers order
releases with the scheme recorded in the manifest; **they never parse tags** (no `tags/list`
sorting, no raw changelog sidecar).

`updates` is one code path on every shape: the channel's pointer (or a version's latest revision)
read from the registry the install records — a mirror with its CA, the operator's registry login
where the mirror asks for one —, its signature checked against the keys the shape's upgrade
trusts, ordered against the running release by its scheme and rendered alike. What differs is
what runs (the VM's OS through the host daemon, a Docker install's `.env`, a helm release's
values) and what the shape's upgrade installs, which `updates` names: the VM's `upgrade` takes
the pointer itself, on any `--channel`; Docker's and Kubernetes' `upgrade --version` take a
version's latest revision on the install's channel, so their `updates` names the latest revision
of the pointer's version, and shows another channel's release without offering it (`follows`).
On Docker and Kubernetes the installer is one release's binary: without `updates` an operator
learns of a newer release only by pulling the installer's `:latest` again, which a stale local
copy of that image answers with an old one.

`yank` sets `yanked: {reason, date}` on the manifest and moves the channel pointer back; nothing is
deleted (installed systems may run it, and rollback may need it). Consumers refuse to upgrade *to* a
yanked release and warn when *running* one.

### 5.1 Signing — a dedicated release key

Off until the project configures a key (`signing: [{ provider: cosign-key, keys: […] }]`); then mandatory.
`signing` is a list, so that several ways of signing overlap as keys do. A payload records a single
provider as an object and several as an array (`spec.Signing`): an installer reads the spec of the
installer it replaces, and the one it may roll back to reads its own, so the common case keeps one
form across Stowages.

- **Key**: dedicated signing keys per project, usually one; two while one replaces the other, each
  signing every artifact. The private key is a publisher secret (a file, an
  env var, or a KMS/Vault URI — cosign accepts the same `--key` forms, so moving the key into Vault
  later changes one value, not the design). The public key is baked into the installer image, the VM
  (`/etc/<name>/signing.pub`) and the chart values.
- **Or a workflow, no key** (`cosign-keyless`): the trust entry is the identity of a GitHub Actions
  release workflow (`internal/identity`), a one-line JSON kept wherever a public key is — the
  installer's `keys/`, the chart's `publicKeys`, `resolve --key` — and decoded in one place
  (`sigverify.New`), so rotation, the Kubernetes narrowing and the refusals apply to it unchanged,
  and an installer that does not know it refuses it as a bad key (fails closed). Signing is in
  process (`internal/keyless`, the publisher's alone): an ephemeral P-384 key, a Fulcio certificate,
  an RFC 3161 timestamp and an entry of the Rekor v2 log, the one taking SHA-384, which is sent a
  hash of the statement alone, so an SBOM of any size is attested. Decided:
  - *Numeric ids are part of the identity*: GitHub hands a freed name to anyone.
  - *A manifest is held to its own version's tag* (`VerifyRelease`): a run on one release's tag signs
    no other release. Other digests carry no version of their own; the manifest pins them.
  - *The run is on the tag, not only its workflow file*: the certificate's name is the workflow file's
    ref, which a branch calling a reusable workflow at a tag carries too; the run's own ref must be it.
  - *Only `push` and `workflow_dispatch`, only GitHub's runners*: a pull request's code never signs.
  - *Sigstore's root moves with the releases*: a program carries one TUF root, and a signing run
    attaches the later roots, `targets.json` and `trusted_root.json` as a referrer of each digest
    (`sigverify.RootUpdate`), verified from the carried root (3 of Sigstore's 5 offline keys). An
    install reads it only when a certificate does not verify. TUF's timestamp and snapshot roles are
    left out and expiry is not checked: offline, neither can prove freshness; an older root or
    targets is refused. An embedded root is refreshed by appending the later ones, the first kept
    (`internal/sigverify/sigstore/root.json`).
  - *Every check of the run is before the first write*: its claims are matched with the spec's
    identity and the release's tag, so a run no install would trust publishes nothing.
- **Transport**: push auth is a standard registry login (§ 5.2), so cosign (v3) pushes its
  signatures itself with the publisher token, as an OCI referrer of the signed digest — a sigstore
  bundle — with no transparency-log upload for a stored key: the trust anchor is the baked public key. Reads need
  only the pull account, so verification works everywhere. A check reads at most 64 bundles of a
  digest, newest first by the annotations cosign v3 writes on each referrer
  (`dev.sigstore.bundle.predicateType`, `org.opencontainers.image.created`), passing over those
  annotated with another predicate (SBOM attestations) and reading unannotated ones (and those
  dated more than an hour ahead, which would otherwise outrank every fresh signature) last: someone
  with push access piling referrers on a release can only push its signature out of the 64 read,
  and a check that left candidates unread and found none answers "cannot check", never
  "unsigned": an install fails closed rather than pass over that release for an older one (a
  denial, as deleting its tags is, never a downgrade); the annotations order the reads, the
  bundles read are still verified. The publisher hands cosign the
  credentials in a private Docker config per call, and refuses to sign where cosign could fall back
  to plain HTTP (a private IP or `*.localhost` registry other than loopback).
- **At once**: up to five digests are signed and attested at once, a signature being mostly the wait for
  Sigstore and for the registry to serve it. What is put on one digest goes one after another (a registry
  without the referrers API lists it in one index, read and written back each time), and cosign makes
  one signature at a time (a key on a token or in a KMS may take one call at a time). The first failure
  stops the others: no tag has moved, and a run again signs what is not.
- **Order**: an image is signed by digest before its tag moves; the release manifest is pushed by
  digest, signed, then tagged — so no tag of a signed project ever holds an unsigned artifact. A
  key whose signature (or SBOM attestation) a digest carries does not make it again, which keeps
  `ship` idempotent; a digest lacking one key's gets it, so every artifact an install checks by
  itself (the release manifest, a disk set's record, an SBOM `audit` reads) carries each key's,
  a re-run after a failure between two keys included. The signer itself refuses a key that is
  none of `public_keys`, so a signature found by each key is a trusted one.
  Within one ship, a digest found signed, or its SBOM found attested, by a trusted key is not
  checked again — not by the release's verification nor by the audit gate, which reads that
  attestation as it was checked; a negative answer or a failure is never kept, and every other
  command (`verify`, `audit`, `yank`, `prune`) reads the registry each time.
- **What is signed**: every artifact an install pulls **and the release manifest** (the
  publisher's own bookkeeping, the `-release-seq` record, is not). The manifest signature is
  the root of trust: it pins every other digest, and every consumer pulls by digest only — so the
  whole release is verified even where per-image verification is not wired.
- **How**: in-process, with sigstore-go — the bundle's DSSE signature by a listed key, over an
  in-toto statement whose subject is the artifact's own digest; no cosign on any target, and the
  publisher's `verify` uses the same verifier (cosign only signs). A signature that cannot be read
  is a failure, never "unsigned". A manifest's digest is always its content's hash (a registry
  asserting another is refused), so a verified digest covers the bytes read.
- **Who verifies**: every release manifest an install reads from a registry, before anything of
  it is fetched — `<short>-stow upgrade --version` (Docker, Kubernetes) and `hostd`'s `updates` /
  `upgrade` (the VM). The manifest pins every other digest (installer, images, chart, OS bundle),
  each pulled by digest. The trust anchor is the installed release's keys: the kept
  `<short>-stow`'s payload, or the `<short>-stow` run's when the kept one carries none (Docker: an
  older installer must not bring back a key a later release dropped), the OS's `<short>-stow` (VM), the `<short>-stow` run's, narrowed to those the
  release's `stowage.publicKeys` value lists (Kubernetes: values, which `--values` overrides, never
  add a key; a key a later release dropped is not trusted again). A VM's channel pointer is followed
  only to a release its tag still holds and that is not yanked. Among a version's
  revisions the latest signed one is taken: an unsigned one cannot hide it, nor yank it; one whose
  signatures cannot be read stops the search, so a read failure never falls back to an older one. Only
  `cosign sign`'s predicate counts (not an attestation by the same key). The first install trusts the installer the operator runs (verifiable with
  `cosign verify` by its tag); the installer's carried release needs no registry read. Stowage
  may later render an optional image admission policy from the public key (enforcing it is the
  cluster owner's choice).
- **Before an install** (`stowage resolve`): a deploy tool pins an installer digest before
  anything runs it, so the publisher binary answers it from the registry alone, with the
  installer's own choice of a revision (the same code: latest signed, live before yanked, fail
  closed on a manifest it cannot read) and the keys the caller gives as the only anchor — never
  the keys a release carries, which would let a release vouch for itself. It names the key that
  signed by its SPKI digest, which `openssl` reproduces, so a caller tells a rotation's old key
  from its new one. `stowage fetch` takes the release the same way (the same code), then reads the
  OpenTofu package by the digest that signed release artifact names (its `dev.stowage.opentofu`
  annotation).
- **No silent downgrade**: the keys are carried by the installed release itself, so an install
  that accepted a signed release refuses an unsigned or wrongly signed one from then on, with no
  extra state; an install of a project that never signed checks nothing.
- **Rotation**: the baked file holds a key *list*, and `signing.keys` signs with a list. A release
  first ships with old + new in both, signed by both (the overlap); releases stay signed by both
  while an install may run one before the overlap, so it crosses any of them, and a later one
  drops the old from both. Signing with both is what spares a lagging install a hop: an install
  trusting the old key alone reads a signature it trusts on every release of the window. Each key
  must be listed in `public_keys` (derived with `cosign public-key` before a writing command
  touches the registry): a key whose signatures no install trusts is a mistake, refused at once
  rather than found by a refused upgrade. Keys are added, never swapped: a P-256 key still
  verifies (lint warns of it, naming the move, and refuses a key on no curve of
  `sigverify.KeyCurves`), an artifact a release reuses gets the signature of each key it lacks, and the
  release manifest records no key (an older installer would read a new field as a foreign
  manifest and stop), so an install that still runs a release before the overlap once the old key
  is dropped is refused the new key's release with the latest release it can take named (the
  latest release after the one it runs, before the one asked, that a key it trusts signs and its
  shape takes, among the 32 latest versions from the one it runs, each judged as `upgrade --version` would pick its revision): a refusal naming its fix, never an automatic hop.
  On Kubernetes the installer run must also carry every key the release lists (its trust is the
  intersection), so the overlap's own installer runs the next upgrade. The releases of the window
  stay published, not yanked or pruned, and in every mirror, while an install may still run an
  earlier release: a VM has no other way across. cosign signs with the hash of the key's curve (SHA-384 for P-384)
  but its `verify` assumes SHA-256, so every hand check Stowage prints names
  `--signature-digest-algorithm`; the in-process verifier takes the curve's hash itself.
- **SBOMs**: a signing release attests an SBOM (SPDX JSON, syft) of each image, the installer,
  the OS bundle and each disk (the bundle's, attested again on the disk, which a VM boots) —
  everything an install runs — with the release key, as an
  in-toto attestation stored as a bundle referrer beside the signatures: the same trust anchor,
  the same storage, so `mirror export` carries it with no new format, and an attestation is
  never taken for a signature (the predicate decides). The SBOM is a property of the digest, so
  it is made once per digest and never re-made by a newer syft: re-shipping stays idempotent and
  needs no graph node; it is not an input of anything. The scanner (grype) is built by `ship` from
  a recipe Stowage embeds, like the front, and published as the release image `audit`, so an
  operator — at a site without internet included — audits with the release's own scanner from the
  registry it already reads, and only grype's database comes from outside (fetched, or given as a
  file). It is built, not mirrored, for the same reason as every image Stowage supplies: what
  Stowage puts in every release must pass the gate below, and upstream's image is rebuilt only on
  upstream's schedule (its Go toolchain lagged the fixes); the recipe raises the toolchain and the
  modules itself, and a registry that takes OCI manifests alone takes it. No SBOM lists the kernel itself or its modules (syft's kernel cataloger
  is left out): a scanner matched the kernel's upstream version against fixes a distribution
  backports, failing every OS bundle on false findings, while the distribution's kernel packages
  carry versions its own tracker reads. Audits and exports run on
  the operator's machine, never on the VM: the SBOMs of a version are in the registry, so the
  version the VM runs is all an audit needs; a VM holds no scanner (the bundle does not preload
  it) and none of its database (1 GB), and its persistent space stays the app's. The export
  hands the verified documents to the operator's own tools, which keep watching them.
- **An audit reads what the operator runs, and says a verdict**: `audit` leaves the VM's OS out
  (the OS bundle and its disks; `--os` reads it alone), as a Docker host or a cluster never runs
  it, and its kernel's thousands of unfixed findings drowned the few that need someone; the
  exit status, `--fail-on` and `--json` hold what was read, so one meaning per run (`--os` "also"
  would make the default's failure depend on an OS the host does not run). No audit runs on the
  VM, so no shape includes the OS by default. The default print counts each distinct finding once
  in one standing — an advisory per source package, as a distribution fixes it once for every
  binary package it builds (a kernel's dozens of packages, busybox's applets would otherwise
  multiply one advisory) — and details only what needs attention — fixable at high or above,
  neither accepted by the release's gate nor said not affected by the VEX — grouped by module
  (artifact) and source package version, whose the module is and what fixes it said once per
  module; a module with nothing to act on is one line, and those with nothing to watch either
  share one, so a release of a dozen artifacts reads on one screen. Its hints are the run's own
  command line, as the publisher's and an installer's programs differ. `--all` keeps the
  per-finding table, `--json` its content: a program reads every binary package and file.
  A tool of the operator's own reads the standard formats instead, through `sbom export`: the
  SBOMs, and the VEX restated per package purl, because grype and Trivy match a statement's product
  against the SBOM's packages (the attested VEX names each program by a purl subpath, which
  neither matches); a package is said not affected only where every program holding it is, as a
  purl cannot tell two programs apart; grype writes SARIF from these (`-o sarif`), without the
  gate's acceptances. `audit --sarif` is the audit's own findings as SARIF for a code-scanning
  view, each standing a suppression (VEX not affected, accepted by the gate: external, accepted)
  rather than a finding left out, so the view shows what was waived and why; the physical
  location is the artifact and file, as a view needs one and no source line holds a finding; the
  fingerprint leaves the installed version out, so an upgrade that keeps a finding keeps its
  alert; the VM's OS is a category apart, as `--os` is a separate audit. The
  gate record is applied by every audit that finds it (it marks, it never hides); a record not
  applied is said in the verdict with why, since its log line scrolled away above thousands of
  findings.
- **The audit gate**: a scan after publication tells an operator what already reached them; the
  gate scans before a channel points at the release, so a fixable critical never reaches the
  stable channel unchecked. It reuses the audit as it is (the attested SBOMs, the same scanner and
  database), judged by a spec policy the publisher alone reads (`audit`: no artifact carries it,
  so tightening it changes no release's inputs). Only **fixable** findings count by default: a
  finding no version fixes cannot be acted on by a rebuild, and failing on it would make every
  release wait for upstream. A finding that must ship anyway is accepted by an allowlist entry
  that names the finding, the artifact and a reason, and **expires** (at most a year ahead): an
  acceptance is a decision that is reviewed again, never a lowered threshold. An entry may be
  narrowed to a package and to the file the SBOM says the package was found in: an OS bundle
  carries upstream binaries built with the same modules, and an id accepted in the whole bundle
  for one late binary would also accept it in a binary whose fixed release is out, or in one added
  later. The file comes from the SBOM, not from the scanner (grype reports no location for a
  package it read from an SPDX document): its match names the package's SPDX id, which the
  document links to the file it was evident by; a package found in two files is therefore two
  findings, so an entry naming one file never accepts the other's. An operating system's package
  (a deb, an apk) is the exception: its evidence is the package database and its own metadata
  files, never its code, so it is one finding with no file — a file per finding there would only
  repeat one package a dozen times. A Go module's finding is judged by the code its program
  links, not only by the module's version: a program built on purpose with an old toolchain (a
  base image's helper) otherwise holds dozens of standard library findings no rebuild will clear,
  though none of their code is in it. The judgement is govulncheck's (the Go team's, in binary
  mode: the program's symbols against the vulnerable functions the Go database names), recorded as
  an OpenVEX document the release keys attest beside the SBOM, so an install reads it offline, and
  never judged by the scanner: grype matches a VEX by package URL alone, which would take one
  program's `not_affected` for another program's same module. Stowage applies it per finding (its
  program, its module, its id or an alias), and takes only `affected` and `not_affected` for code
  not present; anything govulncheck could not judge gets no statement, so it counts as before.
  An entry govulncheck read for a module the program links, and found nowhere in it (another
  platform's flaw, a version range the program is outside), is not affected, for a module
  govulncheck matched at all (one finding of it): its silence on a module whose version it cannot
  read or that the program replaces says nothing: grype matches by
  version alone, govulncheck by version, platform and symbol. A finding is attributed to the
  module that owns its package, as Go resolves it, never to the one govulncheck's trace names,
  which it picks among nested modules differently from run to run. A
  VEX ages, an SBOM does not: each ship and promotion judges the release again and attests a new
  VEX when the statements change, its gate applies that judgement alone (never an earlier one,
  which a database grown since may contradict), and an audit reads the newest; govulncheck's extract of a
  program is cached by its sha256, so the judgement costs a database read, not a layer pull. The
  release manifest does not change: an older reader leaves the VEX unread and counts more, never
  fewer. Two entries that can both accept one
  finding are refused, as a wider entry left beside narrowed ones would silently undo them. `lint` refuses an entry naming
  an artifact the release cannot carry and warns of one expired or ending within 30 days, so a
  mistake shows at a commit rather than in a background ship's log. The escape hatch,
  `--audit-override REASON`, publishes past the gate and is recorded on the release manifest's
  artifact as an annotation, under the signature, rather than in the manifest: installs decode the
  manifest strictly, and the annotation is for the publisher's `verify`. What the gate accepted
  reaches the release's readers in the gate record instead: the gate as it let the release
  through (its level, `fixable_only`, the allowances in force, the override), attested by the
  release keys on the installer's index. Not in the manifest, which is frozen and whose own digest
  an install does not keep; not per artifact, since images are shared between releases and
  channels while accepting a finding is one release's decision; and not as VEX, which has no
  "accepted" status and no expiry, so a third-party VEX reader would take a policy decision for a
  fact about the code. The installer's index is unique to a release (it embeds the manifest),
  every reader has its digest from the manifest, offline too, a mirror's export carries its
  referrers, and an unchanged re-ship keeps it, so a renewed allowance is attested on it again
  without a new revision. The record holds no time, so the same gate gives the same bytes and is
  attested once. A change of its shape is a new predicate type, which an older reader does not
  find: it counts more, never fewer, so it needs no `needs` feature. An audit applies the record
  at its own time, so an allowance expired since accepts nothing, and `--fail-on gate` is the
  gate's verdict run now (`--fail-on <level>` alone would count the unfixable findings a
  `fixable_only` gate ignores). `--fail-on <level>` keeps counting what the gate accepted: it is
  the operator's own policy, which a publisher's allowance must not loosen; the record only says
  why the finding shipped. Each signing key attests the record its own newest does not hold, as
  for SBOMs and signatures, so a key added later carries it too. Newest is the referrer's
  creation time, which no signature covers: whoever can push to the registry can serve any older
  record signed for the same installer again (its level and `fixable_only` too, which do not
  expire), as an older VEX can be; a signed sequence would close it at the cost of a record that
  differs at every ship. A trusted key that signs no more may hold a newer record than the
  signing keys': the ship compares what readers take too, and attests over it. The
  build's per-node and per-field inputs digests (`dev.stowage.node-inputs`) are kept the same way
  and for the same reason: they let a refused rebuild name what changed, which only the publisher
  reads. An
  artifact that could not be scanned is never overridden: what is not judged is not published.
  The report separates the project's artifacts from what Stowage supplies (the images built from
  its recipes, the installer), so a publisher knows which side owns each finding — the OS bundle
  is the project's, its pins deciding what it holds; Stowage's own release runs the
  same policy on what it supplies (`make self-audit`, fixable high and above) before it publishes,
  so a project inherits no fixable finding of Stowage's. A module its recipes force over the
  upstream's release leaves the scan clean, and so unmarked, as does a package a Dockerfile raises
  over its base: that run reads each from the recipes (and the examples' Dockerfiles) and judges it
  mechanically where that is cheap and exact — the module against the `go.mod` of the very release
  the recipe builds, the package against the very base it is raised over, with apk's own comparer
  — so a stopgap the pinned upstream already covers fails the run instead of staying silently. What
  needs judgement stays printed: a later upstream release that would carry the fix (a move of the
  recipe, not a drop), an `apk upgrade`, a module the release does not require.
- **Stowage's images take the archive's packages, never the cache's**: the images Stowage
  supplies pin their bases by digest, yet the OS bundle, the front and the backup runner install
  packages from the distribution's archive (Ubuntu's and Docker's, Alpine's), which moves under
  that pin. BuildKit keys a cached layer by its instruction and its parent, so a cached
  install layer would hold the packages of the first build on that machine for good: a kernel
  security update would never reach a bundle, and the audit gate would refuse every release for
  a fix the archive already carries. Each recipe installs in its final stage alone, named
  `image`, which every build of it runs without the cache (`--no-cache-filter image`), and a test
  holds each recipe to that layout. `STOWAGE_RECIPE_CACHE=day` bounds that staleness to a UTC day
  instead (an argument holding the day, declared at the top of the stage, keys its layers), for
  a publisher building many releases a day — the end-to-end suites — where a fresh install per
  build costs minutes and the archive rarely moves within the day; the stages before it (Go builds of pinned modules) keep the
  cache; the scanner and the volume helper install nothing, their files their pinned bases'.
  `make self-audit` builds the recipes through the same rule (`RecipeCache.Apply`), so it audits
  what a ship under the same setting builds. A project's own images are its Dockerfiles' and keep the cache: a project raises a package by a
  version constraint, which changes the layer's instruction. The archive's state is the one input
  no digest holds: the bundle, which embeds the release's version, is built for every release, so
  each takes the archive as it is then, and a `ship again` of the same release keeps the bundle
  its first run built; the front and the backup runner, whose inputs are their recipes, are kept
  from one release to the next, and a package the archive has fixed since reaches them with a
  `stowage` whose recipe raises it (a version constraint), which rebuilds them whole.
- **No system extension on the VM**: Kairos enables systemd-sysext and systemd-confext, which
  merge any extension image found on the disk over `/usr` and `/etc` at boot. Stowage ships the
  whole system as one OS bundle — by digest from the registry, signed, its SBOM audited, A/B
  rolled back whole — and `host.packages` puts a project's packages in it. An extension would be
  a second path to change the system outside that bundle, one a rollback would not undo (an
  extension enabled for every boot entry stays), and with nothing using it, it is only a place
  where a root compromise survives the next upgrade. On a GRUB install, which the bundle is,
  Kairos does not check an extension's signature at boot (only under Trusted Boot) nor when
  `kairos-agent sysext install` downloads one. The bundle masks both units. Large optional
  add-ons shipped beside the bundle would be extensions published through the registry, signed
  and audited like it — not Kairos's catalog.
- **The initrd's network stays in the initrd**: Kairos's initrd runs networkd with dracut's
  default network on every NIC (DHCP, router advertisements), and networkd in an initrd keeps what
  it set when it stops (`KeepConfiguration=dynamic-on-stop`), handing it to the system. The
  system's networkd then configures each NIC from Stowage's files but leaves routes the initrd
  learnt from router advertisements: a secondary NIC on the primary's LAN held the LAN's prefix
  route for its lifetime (a day), equal to the primary's, and the kernel sent IPv6 replies out of
  it — only on boots where the router answered within the initrd. The drop-in the bundle puts in
  the initrd ends that handover (`KeepConfiguration=no`), rather than a per-NIC `disable_ipv6`,
  which would need one writer per case (the seed, `network attach`, the override, the primary's
  IPv6 on or off) racing the boot's own: every NIC then starts from the system's files, and what
  they say is the whole truth. The initrd asks DHCP under its own client identity and drops that
  lease at switch-root; the system then takes its own, by the seed's DUID, as before.
- **The system image's check is immucore's alone**: in the initrd, systemd's fstab generator turns
  `root=LABEL=COS_ACTIVE` into a `/sysroot` mount (which immucore's mount makes moot: its
  condition skips it) that requires `systemd-fsck-root.service`. Immucore attaches the system
  image read-only and checks it itself, skipping a read-only device; systemd's check runs anyway,
  cannot open the device for writing, and logs exit status 8 at err, on every boot (e2e-vm's
  empty error log refuses it). A mask would leave the generated mount requiring a masked unit, and
  `fsck.mode=skip` would turn off immucore's checks of the persistent partitions too (immucore
  reads it): the drop-in's conditions skip systemd's check alone, for the two labels Kairos's
  entries boot the system image by (`COS_ACTIVE`, `COS_PASSIVE`), in the initrd and on the
  booted system, whose root is the same read-only image. A condition on immucore's presence
  would also skip a root immucore never checks.
- **A NIC no role names carries no address**: once a seed names its NICs by role, a NIC it does
  not name has no address, DHCP or IPv6, by a networkd file sorting before Kairos's DHCP default.
  That default configured it: a NIC the root added before `network attach` named it took DHCP
  and router advertisements on the primary's LAN, its routes equal to the primary's, and a port a
  cable reached by mistake brought the machine up at an address nobody planned. Unaddressed, the
  machine is predictable: its network is its roles', the primary pinned by MAC, and a cable in
  another port reaches nothing until it is moved or the NIC attached — `network` lists those NICs
  by MAC, and the console banner points to it. The link is left up rather than held down: a NIC the kernel
  enslaves to another — a failover's standby or virtual function, which a live migration plugs
  again at any time, a bond's port made outside networkd — carries its master's traffic, and holding every unnamed
  link down cut such a master off; up and unaddressed, with its master kept (`KeepMaster`), it
  serves its master and nothing else, which no list computed at boot could keep up with. It is no
  isolation boundary: up, the link answers ARP for the machine's other addresses (`arp_ignore=0`)
  and takes IPv4 to them (the loose reverse-path filter), where IPv6's neighbour discovery
  answers for the link's own addresses alone, none; a port that must reach
  nothing is unplugged or disabled in firmware. Only
  while the primary's NIC is named: one its rename missed (a NIC replaced) keeps its kernel's
  name, and unaddressed with the rest it would cut the machine off, recovery system included, so
  the boot then removes the file and DHCP takes every NIC, as before. A seed naming no role keeps
  every NIC the primary's.
- **A VM's DHCP identity is its NIC's, not its system's**: a Kairos VM boots two systems, the
  active (or passive) one and the recovery one, each with a machine-id of its own. networkd's DHCP
  client names itself by a DUID of the machine-id by default, so the recovery system took a lease
  of its own, at another address, and Kairos's recovery cloud-config renamed it `cos-recovery`:
  an operator reaching the VM by its name or address found nothing. The seed sets networkd's DUID
  to the NIC's MAC (DUID-LL) for DHCPv4 and DHCPv6, and Kairos's DHCP files, which carry the
  bare MAC, to the DUID too, so every booted system of the VM holds the same lease (the initrd's own
  DHCP exchange, before any stage, keeps its identity); it names the recovery
  system again, after Kairos's step. Its drop-ins sit in directories the image does not ship,
  which yip would make 0744, so the seed makes them 0755: networkd reads its files as its own
  user and skips one it cannot reach without a word. A VM's seed is kept as it was made: a VM
  made before keeps the machine-id DUID, as changing it would move its address at an upgrade.
- **An app's own SBOM documents**: one audit covers the whole stack only if each image's SBOM
  names what the app put in it. syft reads what is self-describing (package databases, lock files,
  Go binaries, Rust binaries built by `cargo auditable`); what it cannot see — scripts a front
  bundles, vendored C, a downloaded binary — the app declares as an SBOM document in its image,
  which syft's SBOM cataloger merges. The image is the one carrier: the document is reviewed,
  built, signed and mirrored with what it describes, and a project needs no spec key for it.

### 5.2 Registry and its credentials

Stowage works with **any OCI registry that supports the standard login** (Basic auth or the token
flow) and OCI referrers. There are exactly two credentials, both plain registry logins every tool
speaks natively (docker, helm, oras, cosign, kairos-agent, containerd):

| Credential | Rights | Holder |
|---|---|---|
| **pull** account | read on the project's repositories | baked into the installer, the VM, the K8s pull Secret; near-public by design |
| **publisher** token (API key) | read + create + update + delete on the project's repositories | `stowage ship / promote / yank / prune` only; env `STOWAGE_PUSH_TOKEN`, never baked anywhere |

No client certificates on the registry: one auth path to build and test, and no per-tool cert
flags. (A front route may ask its own clients for one, `client_auth`: that is the stack's traffic,
not the registry's.)
With `registry.pull: none` there is no pull account: every install reads anonymously, and a
registry that creates repositories private (ghcr) would let a release publish that no install can
read. `ship` reads each repository it writes anonymously — before it builds (what exists),
after the images' push (what the push created, before the long bundle and disk builds), and
before a channel points at the release (all it recorded, by digest) — and stops naming them. The
last check sits after the release is written and before the pointer moves, so nothing an operator
can reach is unreadable, and the next run of the same inputs carries on. The disk builder does not
depend on it: it reads the bundle through a loopback proxy (see the Kairos shape's disks).
Rotating the publisher token touches only the publisher; rotating the pull account gives installs
the new password through its variable at their next run (§ 7 row 25).

**Reference registry: zot** (what the docs and the test stack use; not required). A single Go binary
in one container, no database, OCI-native (referrers, so cosign signatures live beside the image),
with per-repository access control and retention/GC built in:

```json
{
  "http": {
    "address": "0.0.0.0", "port": "5000",
    "auth": { "htpasswd": { "path": "/etc/zot/htpasswd" } },
    "accessControl": {
      "repositories": {
        "atlas/**": {
          "policies": [
            { "users": ["pull"],      "actions": ["read"] },
            { "users": ["publisher"], "actions": ["read", "create", "update", "delete"] }
          ],
          "defaultPolicy": []
        }
      }
    }
  }
}
```

The publisher's htpasswd password is a long random token — that *is* the API key. zot also has a
native API-key extension (per-user keys, labelled, revocable, scoped to repositories), and it works
with htpasswd logins alone, no OpenID (`"apikey": true`; checked by `make e2e` against zot
v2.1.22, which fails if they stop working): a publisher can hold a revocable key instead of the
account password. TLS terminates at zot or at a Caddy in front. Harbor was
considered and rejected as too heavy (many containers + Postgres + Redis) for a single deployment
point.

### 5.3 Cryptography inventory

Every algorithm Stowage, its provider, its module or the VM uses, per surface: where it is set
(one constant or one ordered list, so a change is one edit and its test), and the upstream release
that would bring its post-quantum successor. The rule is in [Decisions](#12-decisions)
("Cryptography"). `TestTheCryptographyInventoryNamesEveryAlgorithm` fails when a curve, key type,
key prefix or TLS version a list holds is missing from the row naming that list, and when the
code names a curve, an SSH key type or a TLS version, or makes a key, outside these lists; an edit
of this table is not docs-only, as that test reads it. Checked 2026-12-11 against the pinned
versions; each row's probe was run on 2026-12-03.

| Surface | Algorithms | Set in | Post-quantum successor |
|---|---|---|---|
| The front's key exchange (TLS 1.2 and 1.3) | `x25519mlkem768` (a hybrid, picked first by Go whatever the order), `x25519`, `secp256r1`, `secp384r1` | `frontCurves` | in use (`x25519mlkem768`); `secp384r1mlkem1024` once Caddy names it (Caddy 2.11.9 refuses the name) |
| The front's certificate | the ACME CA's chain and its P-256 leaf; `byo` as given; `internal`: a P-256 leaf signed with SHA-384 | the CA; Caddy | ML-DSA certificates, once ACME CAs issue them and browsers accept them |
| The `internal` mode's local CA | a P-384 root made, a P-384 or P-521 root signing leaves itself; another root kept, chaining through Caddy's intermediate | `localCACurves` | ML-DSA, once Caddy makes ML-DSA roots |
| CAs warned about | P-256 (Windows distrusts such roots from 2027-02-23, Chrome such server chains from 2027-03-15), an `internal` root Caddy made before 0.56 among them, kept | `distrustedCACurves` | — |
| Release signatures (cosign, verified in process) | ECDSA P-384 with sha384 (a new key's curve), P-521 with sha512, P-256 with sha256 (warned) | `sigverify.KeyCurves` | ML-DSA, once cosign and sigstore-go sign and verify it |
| Keyless release signatures (`cosign-keyless`) | an ephemeral ECDSA P-384 key with SHA-384 for each signature; Sigstore's Fulcio, certificate log, timestamp and Rekor v2 keys (P-384, P-256, Ed25519), and its TUF root keys (P-256), as its trusted root gives them | `internal/keyless`; `internal/sigverify`'s root | as Sigstore's public instance moves |
| Stowage's own release | its checksums signed keyless on P-384 with SHA-384 (`cosign sign-blob --signing-algorithm=ecdsa-sha2-384-nistp384`); GitHub's build attestation on P-256 | the release workflow | as Sigstore's public instance moves |
| The module package | keyless P-256, and a P-384 `cosign sign-blob` beside it | `terraform-stowage-vm` | as release signatures |
| The VM's SSH host keys | `ecdsa-sha2-nistp384` (P-384; pinned, the seed's one-time key too), `ssh-ed25519`, `ssh-rsa` (served for clients offering no ECDSA) | `hostKeyTypes`, `pinnedHostKeyType`, `seedHostKeyCurve`, the bundle's `<short>-sshd-hostkeys`; the provider's `HostKeyTypes` | ML-DSA host keys, once OpenSSH ships them |
| The VM's SSH key exchange, ciphers, MACs | `mlkem768x25519-sha256`, `sntrup761x25519-sha512` first, then the classic ones; AES-256-GCM, ChaCha20-Poly1305 and AES-256-CTR; HMAC-SHA-2 and UMAC | kairos-init's hardening (its pinned `sshd.conf` in the tests) | in use |
| Operator SSH keys accepted | `ssh-ed25519`, `ecdsa-sha2-nistp256`, `ecdsa-sha2-nistp384`, `ecdsa-sha2-nistp521`, `ssh-rsa`, `sk-ssh-ed25519@openssh.com`, `sk-ecdsa-sha2-nistp256@openssh.com`; a P-384 `id_ecdsa.pub` is the default key | `sshKeyTypes`, `defaultKeyFiles` | as OpenSSH's |
| Backups and the secrets export | age: post-quantum `age1pq1…` (ML-KEM-768 + X25519) or classic `age1…` (X25519, warned about), never mixed; ChaCha20-Poly1305 | `pqRecipientPrefix`; age | in use |
| A backup's seal | `hmac-sha384` under a 256-bit key of the install's, over SHA-256 digests | `sealMAC` | none needed: a MAC and a digest keep their strength against a quantum search |
| Content addresses, checksums | SHA-256: OCI digests, the build graph's inputs, the installer's and the disks' digests | the OCI image spec | SHA-256 keeps 128-bit preimage resistance against a quantum search; SHA-512 digests once registries take them |
| TLS clients (registry, mirror, provider) | Go's defaults, TLS 1.2 at least; the verifier per platform ([installer](installer.md), "Which verifier checks a chain") | `registry.MinTLS`; Go | Go's (its default key exchange already offers `X25519MLKEM768`) |

## 6. Operator journey

1. **Bootstrap** — one line, the same for all shapes; the installer image writes a shell script to
   stdout: `docker run --rm <prefix>/<name>-installer:latest > <name>.sh && bash <name>.sh`
   (piping it, `… | bash -s -- <flags>`, works too). The script is a short POSIX stub with the
   installer binary inside it (base64, in a here-document, so nothing is read back from `$0`); it
   extracts the binary into a private directory under the current directory (not `/tmp`, often
   `noexec` on a hardened host), runs it with the script's arguments and removes it. The binary
   carries the operator docs (`docs`) and the release's payload — the manifest, the compose file,
   the spec's runtime view, the trusted keys and, for a Docker shape, each image's config, appended
   to the executable — so an offline install needs nothing else. First question: shape `docker | k8s | vm` (or `--shape`).
   A script is kept and run again, and Docker keeps the image it printed it from unless told
   `--pull always`: an operator would get an earlier release's behaviour with no sign that a later
   one exists. So the extracted binary, and it alone, first reads its channel's signed pointer and
   refuses (exit 1) when that names a later release, printing the one-liner that fetches it. The
   script marks the binary it starts (`STOWAGE_BOOTSTRAP`, the file's own path, checked and removed
   before anything runs), so the check never reaches an install's kept installer, the VM's own or
   one a verb fetches: those run the release they carry, by the rule that a release is run by the
   installer it carries. Only a verb that chooses a release checks (an install, an upgrade to the
   script's, what the release offers, its audit and exports): a verb acting on the release an
   install runs is run by that release's installer by the same rule, so the script of a release
   its channel has moved past must keep running it — on Kubernetes the operator's machine holds
   no other. For the same reason a script's `k8s upgrade` given a change to the running release
   (values, given material, pod settings, pull login) never moves it to the script's release on
   the way: the operator fetched the script, not a choice of release. The refusal names the
   release's own tag, which a later release never moves. A verb given `--version` is the operator's choice of release and runs;
   `STOWAGE_PINNED` is a tool's (the provider runs the release it pinned by digest); a registry
   that cannot be read is a warning, never a refusal, so an air-gapped host still installs.
2. **Inputs** — a terminal form (below) built from `inputs:`: each field pre-filled from the
   environment or the default, secrets masked and generated from the OS's CSPRNG, validation
   inline, a review screen before anything is written; then pre-flight, shape-specific (§ 7 row 6),
   still **before anything is written**.
3. **Fetch** — the channel's release manifest, then exactly its digests.
4. **Start + provision** — Docker: `.env` (0600) + `compose up --wait`, a refusal judged by each
   service's state (running and healthy, or exited 0). K8s: Secret +
   `helm upgrade --install --atomic`. VM: render cloud-config (+ NoCloud ISO, or point at the disk
   image) and boot; first boot needs no registry (images are preloaded). Then the `provision` hook,
   resumable. Docker: a service Stowage adds (`stowage-provision.yaml`, profile-gated, no
   capability, no host file but the file inputs its `env` names) run with `compose run --rm --no-deps -T`; its stdout `KEY=VALUE`
   lines are recorded one by one in `provision.env` (0600) and fed back on the next run, so a
   value it minted survives a run that stops later; inputs come from `.env`, never a second
   questionnaire. It receives only the keys its `env` declares: a hook holds no secret it did not
   ask for, in an image that may not be the stack's own. K8s: once helm has settled the release, a
   Job the installer creates (§ 7 row 8) — the hook's stdout goes to the pod's `emptyDir`, never
   its log, and a step of the release's own installer image records it in a Secret the release
   owns, through a ServiceAccount that may patch that Secret alone; a failure leaves the release
   running and names `k8s provision`.
5. **Done** — print the `front.portal` URL and the credentials file path (a front for L4 routes alone has no portal: the L4 routes' lines are the way in).
6. **Upgrade / rollback** — Docker: the new release's installer runs `upgrade` on the install;
   `<short>-stow upgrade --version V` fetches it first, and a plain `upgrade` by the installer of
   the release the install runs is `upgrade --version` of that version: the kept installer is
   what an operator has at hand, and a fix shipped as a revision would otherwise never reach the
   install (the VM's update check already reads the channel's pointer, revision included). It resolves V from the release manifests
   (the runtime view carries no channel templates, so a tag is never rendered): the install's
   channel, V's latest revision not yanked, read from the registry the install pulls from (a
   mirror holds the release and installer repositories too). The installer is pulled in process
   by the digest the manifest records, checked to carry that manifest, and run as a child with
   the flags given, so its own checks, lock and messages apply unchanged. That check reads the
   payload's release manifest alone, never its spec: the installer of a release a newer Stowage
   built carries a spec this installer's strict decode would refuse, and only it reads its spec.
   Every check (order by the recorded scheme, same routes and TLS mode, added inputs only) and
   every pull come first; then `pg_dump` into `snapshots/` (encrypted to the backup recipients when
   the install has some, recorded by digest), the schema version read, the running
   release (compose files, `.env`, `<short>-stow`, a state record) kept in `.stowage-prev/`, `.env`
   extended and rewritten, `up --wait`, provision. The older dumps are pruned once `.stowage-prev/`
   names the new one, never before: an upgrade stopped at any step leaves the dump the kept
   release's state names. An upgrade is not blocked for want of recipients — a plain dump on the
   data's own host is better than none — but recipients set and unreadable refuse it: a plain dump
   in their place would be silent. `restore --input` loads a dump under the trust of a backup's
   archive: the digest the install recorded, else the operator's word (`--unrecorded`). Unlike an
   archive it may come from an earlier release than the installed one — an upgrade's dump always
   does —, as it carries no volume and the start migrates it. It ends no wait for more than it
   holds: an install made again by `--secrets` whose backup has volumes, or a front with ACME
   certificates, refuses it until that backup is restored, or `provision` ends the wait without one. `rollback` is run by the installer the install
   keeps: the schema-compat provider decides on proof only (a barrier since the recorded version,
   or a previous release that does not read a newer schema; `schema.reads_newer` runs in the
   previous release's image), then the previous files come back, only the release's own
   values (version, revision, images) are taken from the kept `.env`, and the previous release's
   own installer starts it (a re-run of it without the provision hook; a VM's, its boot).
   A schema baseline is an epoch: a release that starts a new one carries a new initial
   migration, so no schema check between two baselines can answer. Both sides of the decision
   are in the two releases' specs (the kept installer carries the installed one's), so the
   database is not read for it; an upgrade or a rollback across one is refused. The other
   release's baseline is read from its installer's `spec.json` alone — that one field, every
   other one ignored — because it is the one fact about another release a baseline decision
   needs, and a release of an older Stowage must tell it to cross out of it: a strict read of
   the whole spec would make every Stowage upgrade that drops a field a release whose baseline
   is unknown, and a crossing that never wipes on a guess impossible. The field's path is the
   spec's Go field names (`Database.SchemaCompat`), unchanged since 0.4.1, pinned by a test.
   On Kubernetes nothing on the cluster holds the running release's spec, so it is read from
   that release's installer, fetched by the tag the helm release records and signature-checked
   like an upgrade's. The way across is `reset-db --new-baseline`, on every shape, run by the
   new release's installer: the reset's wipe, then the new release installed with the install's
   own values; it refuses a baseline it cannot read: a reset never wipes on a guess. On Docker it
   is the upgrade with the dump and the kept release replaced by the wipe (nothing to go back to
   across a baseline). On the VM the release lives in its OS, so the daemon checks the crossing,
   writes the new release's OS and a one-shot mark naming it (`<dir>.new-baseline`), and the boot
   on that OS runs the Docker crossing. The mark stays until the crossing is made — from that OS
   nothing could ask it again — and goes at any boot of another release, so no later boot of
   that release acts on it unasked. The crossing wipes the `data.reset` of both releases (the old
   one's stack holds the data, the new one's names what it will mount), and the plan resolves
   that set before the OS is written. The VM's `upgrade` checks the
   baseline before it writes an OS, so a crossing never costs a reboot and a fallback. A baseline
   is data, read from any Stowage's spec; whether the install's values fit the release is a rule,
   and the daemon judges it there only for a release its own Stowage published: another Stowage's
   rules are its boot's, which may accept what the daemon's would refuse (or the reverse), so that
   release's boot judges, and falls back on a refusal.

### The Kubernetes shape — `<short>-stow k8s`

The same installer binary drives the operator's own `helm` and `kubectl`, as the operator would:
their kubeconfig, their context, their RBAC. A Kubernetes client library would bring client-go
into a binary every shape carries, for what two CLIs every cluster operator has already do.

- **The chart is pulled in process, by digest**: the release the installer carries names the
  chart's digest, so the installer reads exactly that manifest and its one layer (with the same
  pull account and mirror rules as the Docker shape's image pulls) and hands helm a local
  archive. helm never logs in to the registry, and no tag can change what is installed.
- **The secrets live outside the chart**, in a Secret the installer writes (`<release>-stowage`,
  server-side apply, labelled; one of that name it did not write is never written over): a value
  generated once is never generated again — not by an upgrade, not by a helm rollback (which
  restores the chart's objects only), not by an install retried after `--atomic` removed a
  failed one. The chart reads it by name (`stowage.secret`), as it reads the pull Secret
  (`stowage.pullSecret`). Inputs are recorded there too: Kubernetes has no `.env`.
- **A file input reaches a chart as a Secret of its own** (`<release>-stowage-files`, named in
  `stowage.files`), derived on each deploy from the recorded form: mounting that Secret gives a real
  file, which the release's Secret, read key by key into the environment, cannot. A key per input,
  empty while the input is, so a `subPath` mount holds a file either way, as on Docker. A key no input
  declares stays with what it holds, as the release a rollback or a failed upgrade leaves running
  mounts it (a later release declaring the input asks it, as any it adds);
  the Secret is not kept with the data, as the release's Secret rebuilds it.
- **`k8s upgrade` takes `--set`, `--answers` and `--given` over a recorded value**: Kubernetes has no
  re-run, the verb that changes an input on Docker and the VM, so the upgrade applied again is it,
  and one rule holds for the three ways of giving an input. A stray flag is logged as the change it
  makes, and the bootstrap script, whose release nobody chose, refuses to move the release with it
  (an input the running release's spec declares: the Secret may hold one a failed upgrade added). A
  change across a schema baseline (`reset-db --new-baseline`) still sets only what the release adds:
  the database it wipes is not where an input changes. A pod keeps the environment and the `subPath` file it started with, and helm rolls only
  what a template changes, so the installer restarts what reads a key given. It does so even when
  the value is unchanged: helm rolling a failed upgrade back leaves the Secret ahead of the pods, and
  giving the same value again is how that is repaired. Giving never changes a value's form on an
  upgrade: the release a rollback brings back reads the same Secret. TLS is not carried here: the chart's ingress
  and cert-manager own it.
- **Full values on every upgrade, without the operator repeating them**: helm does not merge a
  release's earlier values into an upgrade, so a forgotten `--values` would reset the release to
  chart defaults. `upgrade` passes `--reset-then-reuse-values` (helm ≥ 3.14): the new chart's
  defaults — which carry the new release's images by digest — then every value given before,
  then this run's.
- **helm rolls back what fails**: `--atomic` (helm 3) or `--rollback-on-failure` (helm 4) with
  `--wait`, gated by the chart's readiness probes, as the VM's health gate reverts a bad OS swap.
  A release made again from an export awaits its data (the provision Secret's
  `stowage.dev/restore-awaited` label, the one rule, as the VM's marker): helm then neither waits
  nor rolls back (install, upgrade, rollback, reset-db), nor does a restart of what reads a changed
  value wait for it, as a service may be ready only on the backup that
  `k8s provision` follows, so judging it would remove the release before its data can come in.
  `rollback` is `helm rollback`, after the same schema check as Docker's and the VM's: the
  `sql` provider's queries run with psql in a pod made from the pod template of the workload
  running `reads_newer_image` (its environment holds the database's URL, `shapes.kubernetes.schema`
  names the variable), the schema before each upgrade recorded in the revision's values.
  With no revision given, helm goes to the revision before the latest, which after a revert is
  the failed upgrade and after a rollback is the release just left; `<short>-stow k8s rollback`
  reads `helm history` instead. After a revision that did not deploy, it restores the latest one
  that did (`superseded`, or `deployed`: a failed upgrade leaves the previous revision deployed).
  Otherwise it goes back one upgrade: the latest revision that deployed below the one the running
  revision descends from (following helm's `Rollback to N` descriptions) whose chart or values
  (`helm get values --revision N --all`) differ from what runs, since a re-applied upgrade with
  nothing changed is a revision too.
- **What runs is read from the release**: the values block records the release's identity, so
  `upgrade` orders the release it brings against the one running (by the recorded scheme), and
  `upgrade --version` finds the channel and the registry it was installed from, with no state
  outside the cluster.

### The installer's terminal interface

The installer is the first thing an operator meets, so it is a real terminal application, built on
Charm's maintained components (MIT): **huh** for forms (inputs, selects, confirmations, masked
secrets, inline validation), **bubbles** spinners and progress for pulls and waits, **lipgloss**
for layout and colour. Raw `read` prompts are not used.

- Every form field comes from the spec (`inputs:` prompt, default, `secret`, `required`, `when`,
  `shapes`), so a project gets a polished installer without writing UI code.
- **Non-interactive is first-class**: every input is also an environment variable and a flag, and
  `--answers <file>` takes a YAML answers file, whose reserved `tls` section gives the front's TLS
  settings to an install so that one file describes it whole (input keys are upper case, so none
  can clash; every other command taking `--answers` refuses the section: on Kubernetes the chart's ingress owns TLS, and a VM's cloud-config never carries a private key); with no TTY, or with `--no-input`, the installer
  never prompts and fails listing every missing required input at once. The CI path and the TTY path
  write identical files.
- **Accessible mode** (`--accessible`, `ACCESSIBLE` set, or `TERM=dumb`): Stowage's own
  line-by-line prompts (not huh's accessible runner, which reads end of input as an answer), no
  cursor movement, readable by screen readers; end of input or Ctrl-C aborts, Enter keeps the
  answer given; colour follows `NO_COLOR`.
- **Styled output, one rule** (`internal/ui`): styles, tables and spinners only on a terminal and
  outside `--json`, `--sarif`, accessible mode and `NO_COLOR`; otherwise every helper prints the
  exact text the command printed before it had styles (tabwriter tables, `%-Ns` fields, silent
  waits), which tests hold byte for byte against goldens. Suites, the provider and stowage-deploy
  read only the plain text or `--json`, so styling can never break them. No other package styles or imports
  Charm (the prompter takes huh): CLAUDE.md's code rule, held by `TestNoUIOutsideInternalUI`, so
  new output cannot drift from the one look or leak escapes into the plain text.
- **A ship's checklist shares the terminal with Docker by never redrawing above it.** Docker's
  build output goes straight to the terminal (its own TTY progress, which a pipe would turn into
  plain text), so nothing of Stowage's moves the cursor over it: each step prints one header line
  as it starts (the publisher's `Step`, which never writes to the log), the log's lines go
  indented under it, and the ticked checklist is printed once, when the run ends. The only
  redrawn line is a chunked push's progress bar, the last line, erased before any log line and
  drawn again after it: pushes run when no Docker command does, so nothing else writes there
  meanwhile. Builds and disk images show Docker's own progress, no spinner; a live list redrawn
  in place (bubbletea) would fight Docker for the cursor.
- **The installer's run log is styled in one place** (`Options.logf`): the line's start alone
  (`warning:`, a step's verb), so no message is written twice. Its terminal is shared by every
  copy of the run's options, and a log that is no longer it (a job's, a buffer) or a run under
  `--json` stays plain. A wait's spinner takes the tool's output through a pipe and prints it a
  whole line at a time, as a piece of a line would be erased by the next frame; plain, the tool
  gets the log itself, as before. Compose's `up` is no such wait: on a terminal it draws its own
  progress, which a pipe would turn off. Whatever else writes to the log while a spinner or a
  download's bar holds the last line (a registry client's resumes) writes through the terminal's
  current writer — the wait, else the bar, else the terminal — chosen at each write, so it erases
  that line first; the publisher's run log does the same while its spinner spins (`RunLog.Spin`).
  A bar is never drawn under a spinner: the download then says its progress as lines.
- The same binary is the Docker shape's lifecycle command (`<short>-stow` is a name for it), so a
  re-run takes the first install's flags (`--set`, `--answers`, `--domains`, the front's ports) to
  change what the install recorded.

### Canonical lifecycle command per shape — one verb set

`status health version releases updates changelog upgrade rollback provision
backup{run,list,status,verify} restore reset-db logs ps restart stop start uninstall`
(+ VM-only `network`, `reboot`, `shutdown`).

| Shape | Command | Backend |
|---|---|---|
| VM | `<short>-stow` (root or the `admin` group, no sudo) → host daemon socket | kairos-agent A/B, health gate, rollback-check, network override, cloud-config replace |
| Docker | `<short>-stow` (the installer binary, installed next to `compose.yaml`) | compose, pre-change `pg_dump` snapshot, `.prev` compose, barrier-aware rollback |
| Kubernetes | `<short>-stow k8s …` | helm OCI `--atomic`, `helm rollback`; data on managed PG / CNPG |

Where a verb does not apply, the command says who owns it ("backups are your managed database's job
on this shape") instead of failing obscurely.

### Machine interface — the installer read by programs

CI scripts, handoff tools and the OpenTofu provider (§ 13) drive `<short>-stow` without a terminal.
They read its JSON and its exit status, never its text, which stays written for people. The
interface is an **output** of the installer, not the `command` contract (§ 2.1), which is how
Stowage calls a project's programs: the two never share a reader.

- **`describe --json`** — what the release this installer carries offers, read before anything is
  installed: `format` (this interface's version, an integer moved only on a breaking change; a
  reader refuses one it does not know, naming the Stowage release it needs), `name`, `short_name` (the `<short>` of `<short>-stow`, the
  name of the installer an install keeps), the release
  `{version, revision}`, `stowage_version` (the Stowage that built the installer, which
  `--version` prints too), the channel (empty from the installer an OS bundle carries: one bundle
  serves every channel it is tagged on, so its manifest names none, and the install's channel is
  `status`'s), the shapes, the inputs from the payload's spec (key, type,
  secret, required, optional, shapes, when, advanced, profile, prompt, a default — never a
  secret's), the settings a re-run cannot change (`address`, `registry`, `registry_ca`,
  `channel`), the `registry` prefix its images come from when no mirror is given, the front's
  `routes` (`name`, the `loopback_port` it binds without `--ports`: the names `--ports` takes) and
  the `l4_routes` (`name`, `protocol`, `port`, which no flag moves), so a program tells a route an
  upgrade adds from one the install holds. It comes from the spec the payload carries, so there
  is no second schema.
- **`status --json` on every shape** — the VM's fields (§ 8, the host daemon's status) are the core,
  and Docker's and Kubernetes' carry the same names: `format`, `name`, `installed` as `{version, revision}`,
  `channel`, `installing`, `install_failed`; and on every shape `previous` (the release `rollback`
  returns to, null before an upgrade) and `inputs`, the recorded keys only — never a value, so the
  output can be logged. On Docker and the VM the install records which of its `.env` keys are
  inputs (`STOWAGE_INPUTS`), kept across releases, so `inputs` lists an input whichever release
  declared it: after a rollback, the newer release's input whose value the install keeps — no spec
  the running installer reads names it, and a program would otherwise see it dropped. On Docker and Kubernetes `installed` and `previous` also carry `installer`:
  the installer image by the digest the release manifest records, which each install records —
  Docker in the install directory, carried into the kept previous release; Kubernetes in the
  release's values, so `helm rollback` restores it. On the VM the release is the OS's, so the
  disk, not an installer, carries it. Docker and Kubernetes report the `registry` prefix the
  install pulls from, and Docker what its first install recorded beside it — `short_name` (the
  installer it keeps), `address` and `registry_ca` (`sha256:` of the CA file it keeps) —, so a
  program compares its configuration with what the install holds instead of remembering what it
  gave. Each shape adds its own (the services; the helm revision; the VM's boot fields). A
  refusal of `status --json` prints `{format, refused: {reason, fix, absent}}` and exits 3:
  `absent` (true) says no install is there — no install's `.env` in the directory (a `.env`
  without `STOWAGE_NAME`, which every install records, is a source checkout's or another tool's:
  the record names itself, so no marker file can drift from it; one that does not read but holds a
  `STOWAGE_NAME=` line is a damaged record, refused, as its keys are unknown), no helm release in the
  namespace — told apart from every other refusal (a release not from Stowage's chart), so a
  program's create tells "nothing here" from "something else here". The VM always answers its
  status (`installed` null before the first install), with the first install's `registry`,
  `short_name`, `address` and `registry_ca` as Docker's.
- **A secrets file's `export: true`** — the one input of a run a program reads as part of this
  interface: whether `--secrets` makes the install made again (Docker, the VM) is decided by that
  key alone, so a plan, which runs before any machine exists to ask (a VM's create, a restore's
  settings that must not point a plain install at the old destination), reads it in the file
  instead of a dry run's answer: a dry run could not answer a machine not made yet, and on Docker
  would fetch and run an installer at every plan to decode one boolean. Its meaning moves only as
  a breaking change.
- **`--json` on the verbs that change an install** (install and re-run, `upgrade`, `rollback`,
  `uninstall`, on every shape) — one object at the end: `{format, result: "done" | "nothing",
  release, refused: {reason, fix, absent}}` (`absent` as `status --json`'s, left out when false;
  on the VM, a verb before the first install: the host daemon answers the refusal with `absent`,
  `{error, refused: true, fix?, absent?}`, and its client carries it, so every shape tells "no
  install" the same way). The k8s refusals of a missing release are one: their reason names the
  install to run, with the mirror and its CA the run was given (`--image-registry`,
  `--registry-ca`), and their fix is `install first: <that install>`, as Docker's `holds no
  install` names its own. `nothing` is a run with nothing to do, a dry run or a
  refusal; `release` the release installed after the run, absent when none is; a failure prints
  no object, only its error. The run's text goes to standard error, so standard output is the
  object alone; `upgrade --version` passes `--json` to its child, which prints it. On the VM,
  `upgrade` and `rollback` end as their job schedules the reboot, so `release` is the one
  installed before it, as the daemon's status answers then: the reboot's outcome is
  `status --json`'s (a new `boot_id`, then `boot_settled` and `boot_judged`), never waited for
  by the verb, which runs on the VM the reboot stops.
- **A VM's boot is followed from `status --json` alone** — a program following an upgrade or a
  rollback cannot tell from `installed` and `on_trial` that the boot it reads has finished moving
  the install (a rollback's passive boot is never on trial, and answers before its boot unit is
  done), and reading the event journal for the verdict makes it a second reader of a second
  format. So the status carries the boot's state: `boot_settled`, the boot unit and the health
  gate both ended (active, failed, or inactive with no job queued: a unit skipped, stopped or
  left by a failed dependency ends too), and
  `boot_judged`, the gate's last `boot.judged` of this boot id, which the journal's state keeps
  through rotations (a long-lived boot's verdict is never rotated away) and the status reads
  there alone, never the journal (but once, for a state an older writer left), a gate that finds no
  install journaling `not_installed` so a first install given after it is not a gate that ended
  without a verdict. The verdict records whether the
  gate reboots (`reboots`), and a reboot that fails journals a second verdict saying no reboot
  comes: settled without a verdict (a gate that crashed) and a `went_back` with no reboot are both
  told at once, never by a timeout. The fields sit beside `boot` and `boot_id` rather than
  making `boot` an object: an added field keeps `format` 1, a reshaped one would move it for
  every reader.
- **Exit status**: 0 done or nothing to do; **3 refused** — a rule said no before anything changed
  (a schema barrier or a newer schema, a recorded value set again, a first-install-only setting on
  a re-run, an older or yanked release or one no key the install trusts signed, `--given` with `--version` on Kubernetes,
  `upgrade --version` on an `--offline` install), `refused.fix` advice for the operator — what to run or change; a program shows it, never runs
  it (the reason names the specifics); 1 failed. A
  refusal is one error type in the installer, so a new refusal is a 3 wherever it is raised, and an
  installer run by another (`upgrade --version`) passes its child's status on. 2 stays `kit
  check`'s "unknown". A refusal's `fix` is chosen where the refusal is raised, for the shape the
  installer runs: a fix that holds only on Docker (a `--dir`, the installer the install keeps run
  by hand) is not given on the VM, and when no advice holds there `fix` is absent — still a
  refusal, exit 3. Nothing downstream rewrites, drops or adds a fix, and nothing turns a refusal
  into a failure but the first-change rule. The VM's host daemon answers a refusal as one
  (`{error, refused: true, fix?}`), which its client takes as a refusal, so a verb over the socket
  exits 3 on it; any other error is a failure. A verb whose job started is past its first change: what
  stops it then is a failure. The boot passes `boot-rollback`'s 3 on (its rollback check said no
  before anything changed, after the OS fell back), claiming no change itself, only when no step
  of the boot before it changed anything (a mark it removed counts; a removal that found none
  does not); else, and on any other status of an installer it runs, it fails. On the VM, the
  refusals whose Docker fix names `--dir` or the kept installer (another project's install, one
  kept by another installer name, a rollback or re-run by another release's installer, a kept
  installer that is not the release the install runs, a directory holding files and no install)
  are refusals without a fix: the reason names what is wrong, and no step of the VM's verbs is
  sure to clear it. So is one whose Docker fix is a flag of the upgrade (a port, or an input the
  release adds): the VM's upgrade, checked by its daemon and run by its boot, takes none; an
  upgrade by an installer earlier than the release the install runs (no verb is the fix); and the
  boot's crossing of a baseline when the install runs another release than the one `reset-db
  --new-baseline` confirmed (the boot runs on the target's OS already: a reset-db there does not
  hold). A verb run before the first install is fixed by `sudo <short>-stow install`.
- **`vm seed --json`** — a VM's first-boot material without creating the VM, for a tool that
  creates it with its own means: `{format, platform, user_data, meta_data, host_keys: [{type,
  public_key, known_hosts_line, fingerprint}], host_key_private, disk: {<platform>: {format, image, os_gib, image_gib,
  disk_gib, cloud_image}}, app_gib, disk_file, netboot: {base_url, script_name, boot_script, config_url, user_data_name, kernel_name,
  initrd_name, rootfs_name, ca_name, ca_pem, files}, await_secrets, await_tls, await_given: [<key>], waiting: [<key>], registry_login,
  interfaces: [{role, mac, attach, primary}]}` — everything a
  consumer would otherwise read from the registry or rebuild (the NoCloud meta-data, the sizes a
  disk's annotation records, the disk unpacked from its zstd artifact with `--disk-dir`, the name
  `ship --disks` registers a cloud image under, which is derived from the disk's digest, so no
  record of it is needed), and what the first install waits for over SSH (`--await-secrets`: a
  secrets export, so a machine made again keeps its secrets; `--tls byo`: the certificate; the
  secret inputs `--answers` holds, named in `await_given`: `vm create`'s one rule, awaitOverSSH) — the user-data for `--platform` (the
  cloud-config; never a secret input — those go after the boot, `install --given -` over SSH, given
  by the caller, who holds them: TLS material or a secret input on the seed's command line is
  refused), the one-time host key (one `host_keys` entry, its
  `known_hosts` line under the name `vm-seed-host-key`, and its private key, which
  the caller keeps secret until it retires), the disk image by digest of each platform the
  registry holds a disk for, and `waiting`: the sorted keys of the required secret inputs nothing
  gives, which the first install waits for (never a value; omitted when none); `interfaces`, the
  NICs the cloud-config names by MAC, as the program making the VM must create them (a MAC
  generated here is in the seed alone, so it is printed, never omitted: `[]` for none); `size`, the
  least and the default of the VM's CPUs, memory and app's space (what `vm create` sized a VM by),
  and `firewall`, the sources of SSH and each opened port, for a platform's own firewall. It never asks: `vm create`'s machine flags, the front's, `--set`,
  `--answers` and `--channel` (the channel the first install follows) give it all. It is the seed
  `vm create` writes, built by the same steps (the registry and disk set, the
  machine, the settings, the user-data). A missing, unknown or unoffered `--platform` is refused
  (exit 3) once the registry has been read, naming the platforms it offers — the fix needs that
  list; a registry that cannot be read, or that offers no disk, is a failure (exit 1). The `vm` verbs that reach a VM over SSH (`vm kit`, `vm
  host-key`) require `--known-hosts-line LINE`: one host name and its key (no marker, pattern, list
  or hashed name), checked strictly under that name (`HostKeyAlias`), never `accept-new`; the line is written, its name lower-cased, to a file of its
  own under the state directory, named by its digest, so the `ssh` command a message gives runs
  as the verb's did. `vm host-key --json` reads the VM's own host keys through that pinned key and
  retires the seed's one-time key at once, printing each key the VM serves as a `known_hosts` line: a consumer pins the VM's own key from
  then on, with no file steps of its own. Both documents give keys as typed entries
  (`host_keys`: type, key, line, fingerprint) in one order of preference, never a field named
  after an algorithm, so a key type added (a post-quantum hybrid) is one more entry and one line
  in each reader's own order, not a field and a format on each side; the P-384 key is first, and
  a VM that does not serve its own is refused before the one-time key retires: no pin of the
  type every reader takes would replace it. `<short>-stow host-key --json`, as root on the VM, runs
  that same command locally rather than over SSH (one implementation), for a consumer on the VM
  or one holding no SSH config of the operator's. A refusal of `vm seed`, `vm host-key` or
  `host-key` prints its object as `status --json`'s. Both report the truth of the retirement:
  sshd's reload is checked (the boot's own stage, before sshd may run, keeps the unchecked one),
  and one that did not take is a failure carrying the key and `"retired": false`, as a consumer
  must not take the one-time key for gone. The key and its retirement are no host name's: a name
  no known_hosts line can hold leaves the line out with a note, never refusing the retirement.

## 7. Full lifecycle matrix

**C** = core. **X** = extension (§ 10). **owner** = deliberately delegated.

| # | Stage | Publisher / Docker | Kubernetes | Kairos VM |
|---|---|---|---|---|
| 1 | Author | `stowage.yaml` + `stowage lint` **C** | same file, `shapes.kubernetes` | same file, `shapes.kairos` |
| 2 | Version + changelog | providers; version from a changelog + CalVer month guard as configuration **C**; revisions, `stowage.lock`, Platform block **C** | chart version from the release sequence § 3.1 | `release.json` |
| 2′ | Upgrade Stowage itself | `stowage lock --update` → diff → `ship --revision` or next version **C** | arrives with the next chart/images | runtime inside the OS bundle, via `upgrade` |
| 3 | Build + ship | graph, mutable dev / immutable stable, `verify` **C**; inputs digest, skip/re-tag **C** | chart OCI push **C** | OS bundle + disk images (raw, qcow2, ova, vhd, gce) + cloud publish (aws, azure, gcp, scaleway) **C** |
| 3′ | Sign / verify | detached sign + push by Stowage, verify before pull/upgrade **C** (§ 5.1) | manifest + chart verified by `<short>-stow k8s`; optional admission policy (owner: cluster) **C** | `hostd` verifies before staging **C** |
| 4 | Promote / retire | `promote`, `prune --channel dev` **C**; `yank` **C** | same manifests | same manifests |
| 5 | Discover | installer `:latest` + bundled docs **C**; `releases` from manifests **C** | same installer | same installer; disk image per format |
| 6 | Pre-flight | compose ≥ 2.20, ports, registry login, image presence, offline image check **C** | kubectl/helm present, namespace, DB grant SQL printed **C** | values rendered + validated, disk ≥ minimum **C** |
| 7 | Install | inputs → secrets → `.env` → `up --wait`, loopback vs TLS mode **C** | Secret (idempotent) + `helm upgrade --install --atomic` **C**; DB `external` / `embedded` / `cnpg` **C** (the chart's modes; `examples/full` runs the first two) | cloud-config render → NoCloud ISO / disk → boot → preload → secrets generated **C** |
| 8 | First-run provision | `provision` hook, resumable state, credentials file; `provision --set` replaces a value it returned or sets one its `returns` declares **C** | the same hook as a Job after the release is settled, its outputs in `<release>-stowage-provision` (never a log) and handed back; a failure leaves the release running, `k8s provision [--set]` **C** | provision unit + `<short>-stow provision [--set]` **C** |
| 9 | Reach the portal | prints `front.portal` URL **C** | prints ingress URL **X** | console banner + login issue text **C** |
| 10 | Air-gapped | `--offline` with preloaded images **C**; `--registry` mirror with its CA, filled by `mirror export` / `import` (§ 12) | `--image-registry` mirror **C**, with its CA | first boot is registry-free **C**; mirror and CA from cloud-config for updates and upgrades |
| 11 | Observe | `status`, `health`, `logs`, `ps`; liveness ≠ readiness **C** | `status` **C** | `<short>-stow status/health/ps/logs/events`, console-info timer **C** |
| 12 | Reconfigure | installer re-run is an idempotent reconcile **C**; it changes what it is given — `--set`, `--answers`, `--domains`, the front's ports, its TLS mode (between HTTPS modes) and `byo` certificate — and brings the stack up again; advanced inputs (`advanced: true`) are tunables only `--set` records | `upgrade` with full values **C** | `reconfigure-userdata` (+ `.prev`) then reboot **C** → `sudo <short>-stow install --set …` over SSH, the Docker re-run; the settings file is the first install's |
| 13 | Network / SSH | owner: host | owner: cluster | `<short>-stow network` set / confirm / revert / reset, an addressing change undone unless confirmed in its window (also at a daemon restart or a reboot inside it) **C**; SSH key-only, the admin group **C** |
| 14 | TLS | Caddy acme / dns / byo / internal / none, auto-renew, certs survive reset-db **C** | owner: ingress + cert-manager **C** | same front as Docker **C** |
| 15 | Backup | pre-upgrade snapshot **C**; scheduled backup (systemd timer), `backup config/run/list/status/verify` **C** | owner: managed PG / CNPG **C** | timer, pg_dump → age → rclone, retention, `backup config/run/list/status/verify` **C** |
| 16 | Restore | `restore OBJECT`, `restore --input` (an archive, or an upgrade's dump: the database alone), as the VM's **C** | owner: managed PG PITR | `restore OBJECT`: a host daemon job, the backup streamed from the destination (or the host), decrypted with the key given on stdin, `pg_restore` in one transaction, the services but the database stopped; `restore --input`: an archive streamed out, given back over SSH **C** |
| 17 | Check for update | `updates` from manifests **C** | same **C** | `<short>-stow updates` from manifests **C** |
| 18 | Read changelog | project + Platform sections current → target **C** | same | same, from the manifest |
| 19 | Upgrade pre-flight | mandatory snapshot **C**; yanked / `min_upgrade_from` / barrier warning **C** | same checks **C** | pre-upgrade backup **C**; same checks **C** |
| 20 | Upgrade | compose file moves with images, new `.env` keys merged, `up --wait` **C** | `--atomic`, gated by readiness **C** | kairos-agent stages passive slot while serving; reboot now or later; the inputs the release adds, given to `upgrade`, judged by the daemon and staged root-only for the boot's upgrade, the only run that can take them before it changes the install, which removes them **C** |
| 21 | Health gate / auto-rollback | failure → prints the rollback command **C** | helm `--atomic` reverts **C** | health gate: deadline, all-healthy, diagnostics, grub fallback, loop guard; kept at a rollback barrier **C** |
| 22 | Manual rollback | barrier + reads-newer check, else prints the command that loads the upgrade's dump **C** | `helm rollback` after the barrier + reads-newer check in a pod (`shapes.kubernetes.schema`) **C** | `<short>-stow rollback`, rollback-check refuses only on proof **C** |
| 23 | Reset data | `reset-db`: stack down, the `data.reset` volumes deleted (`keep_on_reset` kept), provisioned as first installed **C** | `k8s reset-db`: uninstall, the release's claims deleted, installed again with its values and Secrets **C** | `reset-db`, a host daemon job, the Docker shape's, no reboot **C** |
| 24 | Rotate secrets | `secrets rotate KEY` for `rotation: true`, three passes (`--stage` → `KEY_NEXT` accepted; swap → `KEY_PREVIOUS` accepted; `--finish`, once the secret's `finish_check` agrees), the stack up again at each; `replace: true` in one pass, confirmed first (nothing of the old value kept: the publisher's word that nothing the data keeps is made with it; lint refuses it on what the database's service reads) **C** | `k8s secrets rotate`: the same three passes on the Secret, each workload's rollout restarted and awaited **C**; the one pass not yet **X** | the Docker shape's verb, a host daemon job on the operator's socket alone **C** |
| 24b | Set a secret | `secrets set KEY` for `settable: true` (opt-in: a database password or an encryption key changed in `.env` alone breaks the data made with it), the value on standard input, the stack up again **C** | not yet **X** | the Docker shape's verb, a host daemon job on the operator's socket alone **C** |
| 24c | Show a login | `secrets show KEY` for `settable: true`, standard output a terminal or refused; the closing report names the logins and the verb **C** | `k8s secrets show`, from the release's Secret (or its secret files' one) **C** | the Docker shape's verb, the host daemon's answer on the operator's socket alone, never logged **C** |
| 25 | Registry credential rotation | `.env` / installer flag **C** | pull Secret **C** | sealed env + `reconfigure-userdata` **C** → the pull account the OS bundle carries; an install's own login, `registry-login` / `--registry-login-file` on every shape (Kubernetes: the pull Secret it writes), comes before it, after the password a run sets; a mirror without one: root's Docker login on the VM |
| 26 | Power / maintenance | `stop` / `start` **C** | owner: cluster | `<short>-stow reboot/shutdown --drain-secs`, disk-pressure hook **C** |
| 27 | Uninstall | `uninstall`: `compose down`, the install's timers and applied network declarations removed; the volumes and the install directory kept unless `--data` **C** | `k8s uninstall`: `helm uninstall`, the installer's Secrets, the hook's account and Job; the claims only with `--data`, kept data keeping the Secrets that answer for it, a chart's own claim (which helm deletes) needing `--data` **C** | owner: the OpenTofu root that made the VM (`tofu destroy`), else the hypervisor |
| 28 | Move host / disaster recovery | `secrets export` on old (the front's local CA with the secrets: a new root would break every client trusting the old) → `install --secrets` on new, `backup config` with the old destination, `restore OBJECT` (or `restore --input …`), the backup proven by its seal under the key the export carried **C** | `k8s secrets export` (the same file, read from the release's Secrets) → `k8s install --secrets` on the new cluster, the hook waiting for the data (a label on its outputs Secret) **C** | `secrets export`, then `vm create --secrets` + `backup config` + `restore OBJECT` **C** |

Rules:
- A verb has the **same name** on every shape where it applies; elsewhere the owner is named.
- Every destructive verb (`rollback`, `restore`, `uninstall`) takes a snapshot first where
  data is local, and refuses only on **proof** of incompatibility — an unreadable database or a check
  that did not run lets the operation proceed (the rollback-check rule).
- `reset-db` means "back to the first setup", on every shape, and is kept simple: it is asked for
  when the data is not wanted, so it takes no snapshot (a confirmation instead) and runs at once,
  with the service down. The initial seed is what a first install runs: the release's migrations
  on an empty database, then the provision hook from the recorded inputs and secrets — so the
  hook's own record (`provision.env`, `outputs`) is forgotten, or it would answer for data that is
  gone. On the VM the host daemon is not in the stack, so no reboot is needed (only
  `reset-db --new-baseline`, which moves the VM to another release, boots into it). On Kubernetes the chart owns its
  storage: the release is uninstalled and installed again with the values it was given, the
  claims its manifest makes or its StatefulSets claim deleted between, the installer's Secrets
  kept; no label contract is asked of the chart.
- Disk pressure is watched on the VM (the host daemon) and on Docker (a systemd timer of the
  install's own, running the daemon's check in the installer's process, the Docker engine's data
  directory read); a cluster's storage is the cluster's. The daemon tells the level, not a policy: the
  body is `{level, used_pct, soft_pct, hard_pct}`, and what to purge, or for how long to keep data,
  is the project's endpoint's to decide. It reaches the service as the health gate does, at its
  container's address on the stack's network, so the service publishes no port for it; a POST
  not taken is tried again after a minute (at boot the daemon starts before the stack), not at
  once, for ten minutes in a row, then on the regular cadence (an address that never comes costs
  no more than a disk that is fine), and nothing is persisted on the VM (the reading is the disk's, the last POST is the
  daemon's memory); a Docker install keeps its last POST in the install directory, as each check
  is a process of its own.
- A secondary NIC's override (`network set --role`) is a record of its own beside the primary's
  (`network-<role>.yaml`), so a release older than it still reads the primary's, and its file is
  rendered under `/run/systemd/network`, not `/etc` (Kairos's persistent state): every boot
  renders it again, so after a rollback to a release that does not know it nothing of it applies,
  and no unit outlives its record. Its unit is `09-<name>-<role>-override.network`, sorting before
  the role's `10-` file, and the image ships the role's MTU and routing drop-in for both names
  (networkd finds a drop-in by the file's name in any of its directories). One revert timer
  serves every NIC, and it records the NIC it is armed for: a change disarms it, so another NIC's
  change is refused while it is armed (a window, or the retries of a revert that failed), and one
  change awaits confirmation at a time across them. A record that does not read may hold that
  change, so every verb but `network` stops on it and names its `network reset`, which never
  waits on another NIC (it drops the record, disarming the timer only when armed for that NIC):
  one rule with one way out, rather than recovery paths per verb.
- The VM's network override has one record, a state file on the persistent partition (the
  override, and the change awaiting confirmation with the settings before it); networkd's file is
  rendered from it — at boot by a unit ordered before networkd, which first undoes a change never
  confirmed, and by the host daemon at each change — rather than kept as a cloud-config fragment
  on `/oem`: the record is strictly decoded, and the boot never runs networkd on a change nobody
  confirmed. It sorts before the cloud-config's static file, so it outranks it without editing
  it. A change is recorded and its window armed before networkd sees it; a revert or a restore
  that fails is retried (15 s, 5 times), and every change disarms what is still pending, so no
  stale retry undoes a later change. The change is applied on the daemon's context, not the
  request's: the change itself may cut the client's session. A record that does not read sets
  nothing, and `network reset` drops it. Beside its networkd file the cloud-config writes the
  network `vm create` gave as data (`/etc/<name>/install-network.yaml`, DHCP included), which the
  daemon answers so an app editing the network starts from what the install set, rather than
  parsing networkd's file back. The file decides what runs and so the answer's `source`; the
  record only describes it, and one that does not read is left out of the answer (logged), never
  failing it. The cloud-config is frozen at `vm create`, so the record's fields may only be added.
  Addressing is IPv4, static or leased. IPv6 is opt-in (`--ipv6`) and,
  once on, on par: off, the link has none at all (no link-local address, router advertisement or
  DHCPv6), so a network the operator never planned for IPv6 never addresses the VM over it, and
  the cloud-config writes its network file even for DHCP, as Kairos's own file would take router
  advertisements. On, networkd takes the router advertisements and, with DHCP, starts its DHCPv6
  client at once (`WithoutRA=solicit`) rather than on a managed flag: the clouds hand out the
  address by DHCPv6, and a LAN without a DHCPv6 server still gets SLAAC. networkd (v259) ends its
  router solicitations at the first advertisement of any router, where RFC 4861 § 6.3.7 desists
  only on one with a non-zero router lifetime: on a link with a non-default router (a Thread border
  router, a home hub) one lost answer of the default router leaves the link without a default route
  until that router's next unsolicited advertisement, up to 30 min. Stowage solicits itself while
  the primary link has no IPv6 default route, rather than reconfigure networkd (`networkctl
  reconfigure` restarts DHCP too): a raw ICMPv6 solicitation, which networkd's own listener takes
  the answer of, so the route stays networkd's. The boot waits a bounded minute for it before
  Docker starts the services (`<name>-route6.service`), so a healthy boot does not run services
  whose IPv6 has nowhere to go; past it the boot goes on, the daemon keeps soliciting with backoff
  to RFC 7559's hour (a link without an IPv6 router is not solicited every minute forever), and the gap is a `status` warning and an event, never silence. One static IPv6 address
  and gateway may sit beside the advertised ones, checked as the IPv4 pair is (a link-local
  gateway is on any link); an IPv6 DNS server needs IPv6 on. All of it is on the VM's one wired
  interface, and one networkd section renderer serves the override and the cloud-config's file.
  An IPv6 address counts as applied only once duplicate address detection passed, so an address
  another host holds is undone like one networkd never applied; the IPv6 default routes are read
  from multipath routes too (the kernel merges a static and an advertised route of one metric).
  The primary link is the one the seed named by the primary's role, never the default route's
  holder: the main table may rank several defaults by metric, another link's first, or hold none
  while a cable is out, and neither makes another link the one `network set` configures. The route
  table decides only where the seed named no NIC, or none has the name, among the wired links first
  and past the links of the release's other roles.
  A LAN (a role of `kind: bridge`) is networkd's, its DHCP server included: it is on every VM, owns the
  links it serves, and needs no daemon, package or second resolver, where Kea (Ubuntu's server for a
  site) and dnsmasq bring one each. The spec names an address, a pool and a lease time, never a setting of networkd's, so the
  server can change under it. networkd holds its DHCP server back until
  `systemd-networkd-persistent-storage.service` hands it its state's directory, which Kairos keeps on no
  partition: a mount of `/usr/local/networkd` comes before that unit (wanted, not required: without it the
  server still serves). The clients ask names at the bridge's own address, which the firewall hands to
  the resolver the containers have, at a fixed address: a move of the LAN changes networkd's file alone, and
  a change of uplink nothing the clients know. An L4 route on port 53 is left out of it by a rule each
  start writes: its service is on the VM's network, so no translation of Docker's would come first.
  A bridge takes a name no NIC of the VM's has: the cloud-config of a VM already made names its NICs for
  good, so an upgrade that makes one of them a bridge is refused. A bridge's own frames are forwarded too, as Docker has the kernel
  filter bridges (`br_netfilter`): the pair of a bridge with itself is always there, in both chains.
  The operator alone changes a LAN: the app's socket is refused, as a change cuts every client off.
  On a VM with uplinks (`host.uplinks`) NetworkManager owns each but the primary, and networkd the
  primary: one owner per NIC, told apart by files of the image (`Unmanaged=yes` there,
  `unmanaged-devices` here). NetworkManager 1.54 checks and ranks several uplinks by itself,
  Wi-Fi and modems included, which networkd (v259) does not; the primary stays networkd's so that
  its addressing, and the revert that keeps an operator in reach, are the same code on every VM.
  So a primary among the uplinks is ranked by the host daemon, judging the same page by
  NetworkManager's own rule: it rewrites the metric of the default route and of the address's subnet
  (a longer prefix than another uplink's default route, whatever that one's rank) in the files it
  renders, which networkd replaces in place, the address and the connections through it kept. The rank is never kept in a
  window's closure: every apply reads it, so a revert armed before a change of rank does not undo
  it. A mode (`uplinks prefer|force`) is metrics and autoconnect alone: changed copies of the
  image's profiles, of the same UUID, under `/run`, which outrank the image's and go with a reboot,
  rendered again by the boot from one record, written once the mode applied (a daemon stopped
  midway finds what its record does not give, and renders the record's). `force` adds a default
  route to nowhere before the primary's, networkd's so that no reload drops it: forced means no
  traffic elsewhere, dead uplink included. `network-online.target`, which the stack's start follows, is
  reached with any uplink: networkd's wait-online counts the links it configures alone, unless one is
  named to it, so a drop-in names them (`--any -i`), read after the one kairos-init writes for the same unit, after 15 s of its own wait, which goes on beside it, as the stack takes
  the primary's MTU and may take its address. NetworkManager's wait-online stays masked: the target waits for every
  such service, so it would add a wait and end none. A radio's connection is the app's, which alone knows its network and secret, so its rank cannot be in
  a profile of ours: it is a default of NetworkManager's configuration (`[connection-…]`, a copy under `/run` for a mode), which
  a new connection takes, and the daemon changes a live one in place (`nmcli device modify`: `device
  reapply` does not read a default again, and a metric the app's profile sets comes before it). So `force`
  ranks a radio behind the route to nowhere instead of disconnecting it: autoconnect is the app's
  too, and the two would race. The radio is named by its type in a `.link` of the image: no MAC to
  learn, and the firewall, the masquerade and the boot's wait name a radio as they name a NIC.
  NetworkManager matches a modem by type under two names, `gsm` and, with no mode before 4G,
  `modem` (Ubuntu's own file lists the first alone). The app's uid is declared in the spec, as three
  files of the image need it (the host's user, without which the bus refuses the uid, and through it polkit's rule) and the compose
  file is not the bundle's input. No bus policy narrows the app further: `unmanaged-devices` is
  strict, and no request over the bus, root's included, changes it. No connection tracking is flushed on a change: the kernel
  drops a masqueraded flow whose route moved to another link. An upgrade on a metered uplink is
  refused, not queued: queued, it would reboot the VM at an hour nobody chose; a scheduled backup,
  which disturbs nothing, is. A container
  gets its DNS servers from Docker as it starts, and an uplink's own server is of no use once the VM
  left it: on these VMs resolved also listens on a link-local address of `lo`, which Docker's
  `daemon.json` gives every container. Of itself resolved (v259) asks one link's servers or another's, a
  captive portal's included, and NetworkManager does not correct it: the host daemon gives the domain
  `~.` to the link in use alone, unless a VPN's link has it. The host's own resolver file is resolved's
  stub there, for the same answers. networkd is told to leave foreign rules alone on every
  VM (`ManageForeignRoutingPolicyRules=no`): by default each reload, so each `network set`, removed the
  rules a VPN of the stack had added. Not foreign routes: those on a VPN's device stay without it, and
  a restarted networkd would take its own earlier routes for foreign ones and leave them beside new.
  The record carries a format version only when an older release would read it otherwise: IPv6 on
  without a static IPv6 address is written in the older format (no version, no `ipv6` key), which
  reads with IPv6 on — so a rollback keeps that override — and one of a later version does not read. Its keys are strictly
  decoded: a release without `ipv6` reading a record with it (a rollback) sets nothing, and the
  cloud-config's network comes back.
- The stack's IPv6 (`install --ipv6`, `vm create --ipv6`): Docker's userland proxy carries an
  IPv6 client to a container without IPv6, but as the bridge's IPv4 gateway, which defeats the
  front's source allowlists and `forward_auth`. `--ipv6` turns IPv6 on for the default network
  (Docker ≥ 27 allocates a unique local /64 and NATs IPv6 with ip6tables), so the client's address
  reaches Caddy, which listens on every address of both families. Compose never changes an
  existing network everywhere (Compose 5 does; 2.20 need not), so with `--ipv6` the default network
  carries a label, and a run whose choice differs from it stops the stack first (orphans too, which
  would hold the network); the label, not the network's IPv6, decides, so IPv6 the project gives
  the network never loops, and without `--ipv6` the project's network definition (an external one
  included) is left alone.
  The engine's ability is probed before anything is written (a throwaway network). Off by default: a host without IPv6 cannot create an IPv6 network. The backup runner
  runs on the host's network, so it reaches a destination and DNS servers as the VM does, IPv6
  included, without needing the stack's choice. The app socket serves these verbs too (the
  operator's choice: the app's admin pages change the network as `<short>-stow` does), but not
  the routes that hand out or replace the secrets, erase or overwrite the data, or re-run the
  hook whose outputs hold credentials (`provision`, `reset-db`, `secrets export` and `rotate`,
  `restore`), nor the removal of the backup settings, nor a change of SSH's sources (who may
  log in, which would let a service holding a token widen its own way in): what a compromised service
  could do with them stays the operator's, over SSH, whatever groups the service has. Of the backup
  settings, the app changes the schedule and the profile; those that lose the backups or hand them to
  another are the operator's until it opens them, and it can lock them all, the lock outliving
  their removal and failing closed; every change the app makes is journaled. The backup before an
  upgrade is the operator's alone to skip.
- `/health` is always-200 liveness; every readiness consumer polls the `health` provider.

## 8. Runtime pieces (generic, parameterised by `name` + spec)

| Piece | Built from | Behaviour |
|---|---|---|
| Installer / `<short>-stow` | one static Go binary per platform (linux/amd64 and arm64, darwin/amd64 and arm64; a target runs linux/amd64; windows later) carried by the installer image's index, the release payload appended at ship time; terminal UI on Charm huh / bubbles / lipgloss | one binary, three shapes, interactive or fully non-interactive |
| Front | Caddy 2.11.9 + the Cloudflare DNS plugin and the layer4 app (caddy-l4), from a Dockerfile embedded in `stowage` (bases pinned by digest, never 2.11.6), built by `ship` into the project registry | Caddyfile generated by the installer from `front.routes` × TLS mode (no entrypoint script: the `sh -c` start alone, for `publish_ca`'s copy and an L4 route's empty ALPN list, adapted to JSON); a site per domain, its routes told apart by path prefix (each a named `path` matcher, `/p` and `/p/*`, in a `handle`, the longest first, the route without one last: a prefix never matches `/pfoo`), a client certificate asked for a whole site so a `client_auth` route has its domain alone; the front runs as a user of its own with no capability and a read-only root (§ 12, one confinement), and listens on 80 and 443 in its container whatever host ports publish them (published only where something serves on them: § 12), and on the public HTTPS port too when it is moved (a second site address), so the domains it is an alias of on the stack's network answer on the port a route's URL names, which an app building a URL from its domain alone (an OIDC issuer) needs; per route, in one ordered `route` block: the source allowlist (an input of CIDRs, empty refusing everyone: a scraper's route needs no port of its own), the login (`basic_auth`, its bcrypt hash kept), header stripping (the login's `Authorization` with it), then `forward_auth` (its address an input, off while empty; the answer's headers copied after the strip, so a client never forges an identity); the values the front reads are checked when given and written into the Caddyfile, and the front carries the digest of its configuration as a label, so a change recreates it; `publish_ca` copies the local CA's root (or byo's `--ca`) into a project volume from the front's own container (a shell loop before `exec caddy`, as the root exists only once Caddy started), not from a second service `up --wait` would have to tolerate exiting; HSTS except `internal`, with `includeSubDomains` unless `front.hsts_subdomains: false` (the reference deployment sends it; a route name with other services under it needs it off); domains are the routes' `domain_input` inputs (`--domains` is shorthand), checked at install; Stowage owns the ACME contact (`STOWAGE_ACME_EMAIL`, refused when malformed, never silently dropped); a byo certificate is checked against every domain at install; `dns-cloudflare` takes its token as a secret given to the front's container (not to the project's services or the hook; a stack that reads `.env` itself sees it), checked in the form the plugin accepts, since the plugin's own refusal prints it; one issuer per mode |
| Volume helper | busybox 1.37.0, from a Dockerfile embedded in `stowage` (base pinned by digest), built by `ship` into the project registry for a `docker` or `kairos` shape with a data volume of a `uid`, pulled with the stack's images on Docker, preloaded by the bundle | run once per start that makes such a volume, after `up --no-start` and before the services start: as root, no network, the new volumes mounted, `chown -hR <uid>` of each whose root belongs to another user |
| Backup | the host daemon (pg_dump inside the database service, age in Go) and a runner image (rclone, from a Dockerfile embedded in `stowage`, base pinned by digest, built by `ship` into the project registry for a `kairos` or `docker` shape with a `pg-age-rclone` or `volumes-age-rclone` backup, preloaded by the bundle) | the dump streamed through age to rclone `rcat`, never on the VM's disk, after each listed volume's tar (the runner's own, the volume read-only, no network) streamed the same way beside it; the size reached checked; the dump last, so a backup holds a dump only once whole; retention by `rclone delete --min-age` on the profile's own dumps, then the volume archives whose dump is gone (an archive is older than its dump); a project without a database (`volumes-age-rclone`) uploads an encrypted manifest (project, release, volumes) in the dump's place, so a backup's last object still marks it whole and names it, and every listing, pruning and restore keys on that last object, whichever it is; its restore decrypts the manifest before stopping anything, which proves the identity and the backup's release, then swaps the volumes alone in; settings (destination, rclone config, recipients, retention, schedule, profile) the operator's, on the persistent partition, set over SSH; the timer's schedule a runtime drop-in; a backup before each upgrade, warn-only. A store is where a backup's objects go — the destination, or a directory of the install's (`keep_local`, the one `backup run --output` streams, an archive `restore --input` was given) — and every backup, listing, pruning and restore goes through one: a host that must hold no credential to any storage keeps its backups, or takes one to stream, and a tool reaching it over SSH pulls each into a store of its own and gives one back. The streamed archive is a plain tar of the objects as stored, encrypted, dump last, its headers fixed by the objects' names: no format of Stowage's own, readable by `tar` and `age`, the same bytes for the same backup; a truncated object fails its age decryption and a missing one is refused by the order, so no checksum of the archive is needed. A digest is recorded by the object's name on the host (`local:<object>`), whichever directory holds it, so an archive streamed out and given back restores as recorded. Those records go with the machine, so each backup also stores a seal, `<backup>.seal.age`: the SHA-256 of what each of its objects holds, authenticated (HMAC) under a key the install generates as a secret and `secrets export` carries. A machine made again from the export proves the old one's backups by it, where `--unrecorded` was the only way; the key is in the export rather than the digests, as an export is older than the backups taken after it. A MAC, not a signature: whoever proves is whoever holds the install's secrets, and it adds no signature algorithm to move. The seal names its objects, so one backup's cannot vouch for another's, nor for an object added beside it; it digests what each object holds, not its stored bytes, so a tool that encrypts a backup again for other keys (an operator taking it over) keeps it proven, at the price of decrypting each object twice in such a restore; and it is encrypted as every other object, which a reader of the archive expects of each. It does not prove a backup is the newest: the name, which the seal covers, says when it was taken, and the restore's question shows it. One that differs from its seal is refused whatever `--unrecorded` says, as from its record. In the `acme` and `dns-cloudflare` modes every backup also archives the front's ACME account and certificates (Caddy's `acme/` and `certificates/`) as one more volume's archive, `<backup>.stowage-front-data.tar.age`, a name no project volume can take: it rides every rule an archive already follows (digest, pruning, export, import), so no new object kind exists. A machine made again from a backup would otherwise ask the CA for every certificate again, and a few rebuilds a week meet Let's Encrypt's duplicate-certificate limit; so while it awaits its data its front waits too (scaled to 0), and the restore puts the archive back before anything stops, only into that waiting front: a front that has run holds newer certificates than any backup, and keeps them. While a machine made again awaits its data (its marker stands), nothing waits for its stack's readiness: no start (Compose without `--wait`), and not the health gate off trial (the boot unit and the release judged alone): a service may hang on the data the backup holds, and the restore that brings it runs only after the install that began the wait succeeded, so waiting would deadlock the recovery. The marker is the one rule, read where readiness is judged; what ends the wait (restore, provision, reset-db) removes it, then starts the stack, which waits for its readiness and fails when it is not ready; until then what waits for a start that came up (tls.prev, a change's marker) stays. A boot on trial is judged whole: falling back is what its judgement is for |
| Host daemon (`hostd`) | Go, in `stowage`: `<short>-stow hostd`, a systemd service on the VM (not a privileged container) | JSON over HTTP on a unix socket (`root:admin` 0660): status, services, logs, service actions, provision, updates, upgrade (kairos-agent writes the release's bundle, by digest, to the passive slot; then a reboot), reboot / shutdown after a drain; one job at a time; the same API on an app socket, behind a token per service that reaches the groups of routes `shapes.kairos.host_api` gives it, mounted only into the services it names (served while the OS's release or the installed one names some: an upgrade's boot brings the installed release up first, its services still reaching the daemon). health, rollback to the passive system (a job: the boot assessment marked, the job ended, then a reboot 5 s later, so a client on the VM reads the end before its session stops), reset-db (a job, no reboot), the network override (set / confirm / revert / reset, its revert timer), backups (settings, a job, status, list, verify — a job too), an event journal in the install (jobs started, ended or lost, reboots scheduled and cancelled, boots and the health gate's verdicts, the first install's end, and each change a request makes of the network, SSH's sources, the uplinks, a service or a set's elements, with the socket it came by; appended by the daemon and the gate under one lock, numbered for the journal's life, read with a long poll), the disk-pressure watch (the persistent partition read at start and every 10 min; at `soft_pct` a POST to the hook's service at its container address, bearer `auth_secret`; past `hard_pct` a console banner) |
| VM verbs | `<short>-stow` on the VM | client of `hostd` for root and the `admin` group, names derived from `name` |
| VM install | `<short>-stow` in the OS bundle, the release it carries without its publication | the Docker shape's install from the preloaded images (by digest tag) into the persistent partition; at every boot the same release comes up again, the release the last upgrade replaced goes back (with the install's own, newer `<short>-stow`), any other is upgraded to the OS's release |
| Health gate | Go + systemd | deadline / all-healthy / diagnostics / Kairos boot assessment for the fallback / loop guard; probe from the `health` provider |
| rollback-check | shell | record / check / exit 3 on proof; queries from the `schema compat` provider |
| VM base | the OS bundle's Dockerfile and files, embedded in `stowage` (`internal/kairos`): kairos-init, Docker, preload, expand, sshd, sudoers, console; then bootstrap, apply, nftables, console-info, units | paths and units derived from `name`, volume ownership from `data.volumes` |
| Cloud-config | template + values + render + seal + cidata | generic sections (vm, network, secrets, registry, TLS, backup) + `inputs` |
| Helm library chart | named templates | secret `lookup`-reuse, PG modes external / embedded / cnpg, two-URL contract |

**Stays in the application** (as hooks or project files): the provisioning wizard calls, backup
profile table lists, the maintenance endpoint, application env blocks, the
migration barrier naming convention (exposed through the `schema compat` provider), the Helm chart.

## 9. Repository layout (Stowage itself)

README's [Repository map](../README.md#repository-map) is the layout, one line per package; it
changes with the tree in the same commit.

## 10. Extensions

| Extension | Matrix row | Size | Why |
|---|---|---|---|
| K8s portal URL | 9 | S | parity with Docker |

## 11. Phases

Progress: phase 1 has `lint`, `project-version`, `changelog`, `plan`, every version and
changelog provider, the inputs digests, and the registry side for images and the release manifest
(`ship`, `verify`, `promote`, `yank`, `prune`, `releases`, tested against zot by `make e2e`),
signing with a cosign key, and the Docker shape's installer (`install`, re-run, `status`,
`provision`, `upgrade`, `rollback`, every TLS mode), published by `ship` as the installer image
with the front it runs, and `upgrade --version`. `make e2e-docker` walks it with the real binaries
against zot and the local Docker engine: the bootstrap one-liner, a re-run, `upgrade --version` to
two later releases, a rollback the schema check allows, and one a rollback barrier refuses;
`make e2e-full` walks `examples/full` the same way on the Docker shape (CalVer, token pushes, a key
from the environment, the `sql` schema check against a real Postgres, a provision hook's outputs,
an extension's input set and cleared) — the parity proof on a project shaped like the production one.
`stowage lock` pins the publishing `stowage`, and `stowage hook post-commit` ships a commit that
moves the version. `ship` publishes the Kubernetes shape's chart (one repository per channel,
images by digest, signed, verified, promoted and pruned with the release), and `<short>-stow k8s`
installs it (`install`, `upgrade`, `upgrade --version`, `rollback`, `status`); `make e2e-k8s`
walks it on kind, the cluster pulling from zot with the pull Secret, and `make e2e-full-k8s`
walks `examples/full`'s chart there (an external database by secret inputs, an embedded one
`reset-db` wipes, migrations under a lock with two replicas, the provision hook a Job the
installer runs after the release, its outputs handed back, a failure leaving an upgrade running),
and `make e2e-full-vm` installs it on a TrueNAS VM from a mirror (its upgrade and rollback are the VM machinery's, which `make e2e-vm` proves). `ship` builds the Kairos
shape's OS bundle (kairos-init on a pinned base, Docker, the release's images preloaded) and its
disk images (raw, qcow2, ova, vhd, gce; `cloud_publish` adds the format each cloud imports — AWS
raw, Azure a fixed VHD, Google Cloud a `disk.raw` tar.gz, Scaleway a qcow2), keeps them across ships and re-tags them on a
promotion; `make e2e-kairos` builds them for real against zot. Only the raw disk comes from
auroraboot; every other format is converted from it by the clouds' documented recipes (qemu-img,
tar), so one auroraboot run serves them all and each format's conformance is checked by `ship`,
not taken on trust. auroraboot, a privileged third-party image, holds no registry credential: `ship`
serves it the bundle read-only on a loopback port (GET and HEAD of that manifest, by digest, and
its repository's blobs), the proxy holding the publisher's account (pull-scoped where the
registry issues tokens) and asking auroraboot for an account of its own, a one-run random password
in a private Docker config file — a loopback port is open to every local user, and a command
line is readable by them. So the disks build from the registry whoever else may read it, and the
publisher's account never enters a container. auroraboot's loop devices are the host's, which two runs at once
race for: its container takes one fixed name, which the Docker daemon grants one container at a
time — a lock the host's daemon holds, whichever process, user or mount namespace builds, where a
lock file would be one namespace's — and a build finding it taken waits. The test suites, each with
a cache of its own, then run side by side, their auroraboot runs taking turns. `ship` registers each `cloud_publish` disk in the
publisher's account of that cloud through built-in OpenTofu modules per cloud — an upload (bucket
object, S3 object, page blob, Object Storage object), the image made of it (Compute Engine image;
import-snapshot → AMI; Azure image; Block Storage snapshot import → instance image), then the
upload destroyed, since a disk may carry the pull account and a bucket is
often read more widely than the images — with the publisher's credentials from the environment,
which nothing in a release carries. The modules pin each provider's exact release with its lock
file's checksums, and OpenTofu runs with an empty CLI configuration, so the provider binary that
receives the cloud credentials is the one checked. OpenTofu,
not the clouds' SDKs: each cloud's pinned provider knows its upload and import, and adding three SDK trees to `stowage` would only repeat them. The disk is read back from
the registry by digest, so the image is exactly what an install fetches; the image is named by
that digest and its OpenTofu state and id kept in the publisher's cache, keyed by the cloud's
settings; without them, a probe module looks the image up by name in the account, so it is
registered once whatever machine ships after, and a stopped run resumes. Scaleway lists images
by name alone, not by tag: its probe finds the disk's Block Storage snapshot by its tag (the
description naming the digest), then the image of the name, which fails when a snapshot was made
without its image. So a stopped run whose image state holds a resource still probes, takes an image
found, and otherwise — none, or on Scaleway a lookup failed past init — resumes from its states. The release manifest does not record it: an
image lives in one account, and an install takes the disk. The bundle carries `<short>-stow`:
it installs the release on the VM from the preloaded images, brings it up, upgrades it or goes
back at boot, and serves the host daemon (status, services, logs, provision, updates, upgrade
through kairos-agent, reboot); `make e2e-kairos` runs it on the local Docker engine, including a
boot that upgrades and one that goes back. `<short>-stow vm create` writes a new VM's disk (by
digest, in its platform's format) and its cloud-config (a NoCloud seed ISO, or a cloud's
user-data), whose settings the first boot installs from; the services the spec names reach the
host daemon on its app socket with a token. `vm seed --json` gives an OpenTofu root the same
material, which makes the VM (§ "Stowage owns no infrastructure state"); `make e2e-vm` makes one
on a real TrueNAS host from a test root of its own. Next: the mirror for sites without internet (`mirror export` / `import`, a CA on
every shape, the VM end-to-end test upgrading through it), then the health gate.

| Phase | Scope | Proof |
|---|---|---|
| 1 | CLI: spec, lint, providers, graph, ship / verify / promote / yank, release manifest. Docker shape: installer + `<short>-stow` with every **C** verb | `examples/minimal` walks every Docker row of § 7 on a clean host (lifecycle smoke) |
| 2 | Kubernetes lifecycle + installer; Kairos bundle, hostd and its verbs, health gate, cloud-config | the same walk on kind and on a Kairos VM, including a forced health-gate rollback and a refused barrier rollback |
| 2b | accepted **X** items | each added to the lifecycle smoke walk |
| 3 | Adoption proof: `examples/full`, a working stack shaped like a production project (stand-in services migrating a real Postgres through two roles, a provision hook, an extension it takes the URL of, signed CalVer releases with token pushes, external database URLs on Kubernetes) | its Docker, Kubernetes and VM install, upgrade and rollback end to end (`make e2e-full` for Docker, `make e2e-full-k8s` for Kubernetes, `make e2e-full-vm` for the VM) |

## 12. Decisions

- **A product's OpenTofu roots ship in its release, as the OS bundle does** — a deploy tool that
  applies a product's roots needs the roots made for that release, from the registry it already
  trusts, checked by the keys it already holds. The package follows the OS bundle's pattern, not
  the chart's: it embeds nothing of the release, so its inputs digest alone decides keep, re-tag
  or build, it lives in one repository under the release's tag (no per-channel repository, no
  version of its own, no sweep), and a promotion re-tags it; a chart carries the release's
  version and values, which the package has no use for. It is OpenTofu's own module package (OCI
  image manifest, `application/vnd.opentofu.modulepkg`, one zip layer), so an `oci://` module
  source reads it too, and one deterministic zip, so equal files make an equal digest. It is the
  publisher's alone: the installer neither carries nor reads it, and its absence changes nothing
  an install does; its digest is the release artifact's `dev.stowage.opentofu` annotation, not a
  manifest field an older installer would refuse, so `schemaVersion` stays. `stowage fetch`
  trusts it through the signed release artifact's digest, not its own signature: the release
  artifact's signature by a `--key` already vouches for every digest it and its annotations name, as an install's check does
  for images and the chart, and a read by digest checks the bytes — one signature check per
  release, the same on a mirror (the package is signed all the same, for `verify` and a reader
  who checks it alone). An `oci://` source in a root checks no signature; that is why `fetch`
  exists. Modules a root uses are vendored at ship (`opentofu.modules`, pinned by digest) rather
  than left as `oci://` references: the package is then complete — an operator's `tofu init`
  needs neither the module's registry nor its credentials, a mirror carries one artifact, and
  the package's digest covers every line it runs. Each root's lock file must hold a hash for every
  operator platform, so `tofu init` on any of them installs the providers the publisher checked
  without rewriting the lock. State, variable values, backend settings, crash logs, the CLI's
  configuration and credentials and override files are never packaged, and a saved plan or a
  plan, state, outputs or run's log as JSON refused: they are one operator's working copy. A vendored
  module's working copy, kept for the project's own `init` and lock, is never read: the pinned
  package takes its place. `fetch` makes its directory whole (a temporary one beside it, renamed
  in one step, refused when the directory has appeared since) and never writes
  into one that exists: a failure it returns leaves no directory, and only a killed run leaves
  its hidden `.<DIR>.partial-*` beside it. A symbolic link is packaged as a copy of the file
  it names when it is relative and written clean, its `..` all leading (so the file copied is the
  one the link names on disk): roots sharing a file
  keep one source, and the zip still holds regular files alone (a link inside a zip is what an
  unpacker could follow out); any other link is refused, never followed. A module packaged by
  itself, with no project around it, goes through `stowage opentofu push`: the same reader,
  refusals and zip as `ship`'s, so the package `opentofu.modules` vendors is made one way, never
  by a second packer (oras and a zip script would be one). It does not sign: signing is the
  release's (a project's key, or a CI's keyless identity), and `ship` trusts a vendored module by
  the digest pinned, not by its signature. A tag holding another package is refused, so a
  release tag names one package; a registry has no compare-and-set, so two pushes racing on a new
  tag are not caught (a release's tag is pushed from one place).
- **Cryptography: new installs on the strongest algorithm both ends support, old ones moved by
  the upgrade; each algorithm in one place** — where Stowage is at both ends (the seed, the
  provider, the module, the VM's SSH), a new install uses CNSA 1.0 (P-384, SHA-384) or a
  post-quantum hybrid, and an install made before is moved by its upgrade with no compatibility
  kept (no fallback, no second field), the CHANGELOG saying what its operator does. Where a third
  party's client connects (a browser, a TLS 1.2 client, an OpenSSH client), an algorithm is added
  beside what is offered, and nothing such a client relies on goes. The `internal` mode's local CA
  serves demos: its root is never replaced. Each choice is probed against the pinned versions
  before it is taken. For agility, each algorithm choice is one constant or one ordered list, read
  wherever it applies, and every format another tool reads lists keys as typed entries (`type`
  beside the key) chosen by one preference order, never as a field named after an algorithm, so
  a new algorithm (an ML-DSA hybrid once the upstream ships it) is one entry and one test. Every algorithm in use is in the [inventory](#53-cryptography-inventory), with the upstream release that would bring its post-quantum successor. The front
  adds `secp384r1` to Caddy's default key exchanges and keeps its P-256 certificate: a P-384 leaf
  refuses a TLS 1.2 client offering P-256 alone (in TLS 1.2 its curves bound the certificate's),
  TLS 1.2 stays for the clients that have nothing newer, and Go picks the post-quantum hybrid
  first whatever the list's order, so the list only says what is allowed. Caddy names
  `x25519mlkem768` alone of the hybrids (an unknown name keeps the front from starting).
  Backups and the secrets export take post-quantum age keys as age does, refusing a list mixing
  them with classic ones (age would refuse it too, at the run: the file would be open to a
  quantum computer through the classic key); the old identity keeps reading the archives written
  before. A list of classic keys alone is warned about wherever it is given, shown or used (a
  backup's log), never refused: the keys an operator holds decide, and a refusal would stop the
  backups of one who has no post-quantum key yet. The `internal` mode's local CA of an install entering that mode is a P-384 root the
  installer makes (Caddy makes P-256 alone), placed only into a volume holding none, so a root
  clients trust is never replaced; its name ends with an ID taken from its key, since Windows'
  chain engine refuses a leaf whose root shares its name with another root it trusts (Caddy's own
  after `caddy trust`, another install's), and a kept root keeps its name, as renaming it would be
  a new root to trust again; it signs the leaves itself (`sign_with_root`), as Caddy makes
  its intermediate P-256 at each renewal, which would bound the chain to P-256 again. The leaf
  stays P-256 for the TLS 1.2 clients above, signed with SHA-384 (OpenSSL verifies it offering
  P-256 and SHA-256 signatures alone: a verifier trusting a P-384 root reads P-384). The choice lives beside the root
  in the front's volume (a snippet the internal issuer imports by a glob, which matching nothing
  adapts to the same configuration as `local_certs`), so whatever places a root — a new
  install, `--secrets`, Caddy itself — decides it with the root, and no recorded value can
  disagree with the volume. Each start keeps that one snippet, holding `sign_with_root` alone, so
  no configuration in the volume outlives the start that rewrites the Caddyfile. The new root's
  record is written before `.env`, as the export's records are: a re-run, which makes none,
  places it. A P-256 root, Caddy's or restored, chains through the intermediate. A CA with a
  P-256 key in what the front serves or trusts is warned about, never refused: Windows distrusts
  such roots from 2027-02-23 and Chrome, Edge and WebView2 refuse such server chains from
  2027-03-15 (neither exempts a locally installed root, and Chrome may move its date earlier),
  but a chain the operator cannot change yet must still serve. The files the install holds are
  read where they are; the chain an ACME CA issued or a local root signs exists only in the
  front's volume, so `status` reads it the way a client does, by a handshake on the loopback,
  which needs neither a container run nor a volume path; the host daemon answers its polls with
  a chain it read in the last 10 minutes, so a poll opens no handshake; a route with `client_auth` is passed over, its handshake refused and logged by the
  front at each poll (a domain whose ACME certificate is still pending is not: the front may log
  it until it holds one). The ACME directory's root is not checked: only the front's ACME client
  trusts it, no browser sees it. The P-256 intermediate an `internal` front serves marks a root
  made before 0.56, which the mode never replaces, so the fix is a new install, not made from that
  install's export. The VM is
  pinned by a P-384 SSH host key (kairos-init's hardening already offers `ecdsa-sha2-nistp384`
  and `ecdh-sha2-nistp384`; Kairos makes ed25519 and RSA keys alone), made once by a unit of the
  bundle and never replaced, so a pin taken on it holds; the seed's one-time key is P-384 too, so
  every pin, from the seed's to the VM's own, is of one type. Its ed25519 and RSA keys are served
  beside it, for a client that offers no ECDSA; a P-256 key a VM holds is not: an upgrade stops
  serving it (no pin of Stowage's is on it, and keeping it would keep a curve the cryptography
  rule moves off). sshd's `HostKey`
  lines are written at each boot from the key files there rather than fixed in the image: any
  `HostKey` line turns sshd's defaults off, so a fixed list must name every key a VM may hold,
  and sshd logs a named key it cannot load as an error, which a
  healthy boot does not log. The list is read after the seed's drop-in, which names the one-time
  key first: sshd serves the first key of a type (and curve) it loads, so the VM's own P-384 key
  listed before it would replace the one-time key the seed pins.
- **Nothing of the OS bundle in Kairos's persistent state; every reliance on Kairos pinned** —
  Kairos keeps `/etc/systemd` and `/etc/ssh` (its `PERSISTENT_STATE_PATHS`) on the persistent
  partition and fills them from the booted image at every boot with `rsync -u` and no `--delete`:
  a file an image ships there is never removed nor replaced by an older one, so it outlives its
  release, a rollback included, and `/etc` overrides `/usr/lib`. The bundle's units, drop-ins,
  enabling links and SSH settings live in `/usr/lib`, which leaves with the image; what earlier
  bundles left in `/etc` is parked, not deleted (`/etc/systemd/<name>-retired`), as Kairos parks
  its own stale units, by exact name and before systemd reads its units (the `initramfs` stage):
  a rollback to such a bundle gets its copies back from its own image. What stays in `/etc` is the
  same in every release (the two SSH `Include`s, an alias and masks of packages' units, whose names a
  `/usr/lib` file would replace). Kairos's website lags its releases, so what Stowage relies on
  is read in the pinned releases' source and pinned twice: the kairos-init files the build edits
  or reads by their sha256 at build time (testdata holds the copies, a test ties the two), and
  the agent's, immucore's, yip's and auroraboot's behaviour as verbatim excerpts a test asserts,
  refusing another release until it is read again. An upgrade's job frees the system it runs
  from the "written, not booted" mark only when `kairos-agent` failed before it handed the
  finalize to the new system (its own log line, pinned) with both system images as they were:
  from the handoff on, the new system may have relabelled images or written GRUB's entries.
- **The publisher says how the chart serves a guarded route** — on Kubernetes the chart's ingress
  serves the front's routes and Stowage enforces none of their guards, so while the chart may
  route lint warns of each guarded route until the publisher answers it: not served
  (`shapes.kubernetes.unserved`), or guarded by the chart's ingress or the operator's (`guarded`);
  an L4 route with an `allow_input` the chart publishes alike.
  Lint reads no backend to decide or to check either answer: a chart is Go templates, and a
  reader that renders nothing (Helm's engine would bring Kubernetes' libraries, and default
  values hide the resources an operator turns on) always meets a construct it reads wrong — one
  dropping the warning there would open a route, one refusing an answer there would leave the
  publisher a warning it cannot answer. The answer is the publisher's statement, as the chart's
  own security is.
- **A VM's mirror login is given over SSH, as a Docker config entry, by a verb of its own** — a
  VM pulls from its mirror by itself, so a mirror that refuses anonymous reads needs a login on
  the VM. Its form is one Docker config `auths` entry (option (a) over a user flag and a password
  on standard input): the format `docker login` and the OpenTofu provider already write, one file
  for one host. It never rides the cloud-config, which a platform keeps readable (user-data), but
  goes over SSH once the VM answers, pinned to the seed's one-time host key, as the secrets do;
  it is recorded root's alone beside the install directory, so the first install, upgrades and
  rollbacks (which move the install's state) never touch it, and the next run replaces it. It is
  used for its host alone — the reads of a mirror take it, the release's own registry keeps its
  pull account, which is never sent to the mirror. It is a verb (`registry-login`) rather than an
  `install` flag: the install over SSH reads its secrets on standard input, which one call cannot
  share, and a VM's first install reads nothing from the mirror (its images are preloaded), so
  nothing waits for the login and it is given before the install, or any time after, alone. The
  one read before it can arrive — a first boot switching to another release's OS — is refused at
  `vm create` and `vm seed` instead of waited for: the fix (the mirror carrying the release's own
  disks) is the operator's, and a boot blocking on a file over SSH would race the install.

- **A pull credential per install is the operator's login, taken per install (TODO option (d))** —
  the account baked into every installer and OS image reads every install's images, so one leaked
  installer exposes them all. Minting per-install accounts would need a mint operation, an issuing
  credential and revocation per registry; the registry already does all three for an operator, so
  Stowage only takes the login it minted, as the VM's mirror login above (one `auths` entry, one
  host), on every shape: Docker records it beside the install as the VM does (outside the moving
  state; given by an install flag, since Docker's install reads no secret on standard input it
  cannot share, and by the same verb later), Kubernetes records it as the pull Secret itself,
  labelled so a run without the flag keeps it. One rule on every shape: a login is for the host
  of the registry the install reads, the release's own or its mirror, and is never sent to
  another host; on the release's own registry it sits between the password the operator sets for
  this run (an explicit rotation wins) and the baked account (the fallback that keeps an install
  without a login pulling). It is not in `secrets export`: it is the operator's credential for one
  machine, minted again (or given again) for a machine made again, so a recovery file never
  carries a registry login.

- **Signing** — a dedicated release key; cosign pushes signatures as referrers with the publisher
  token (§ 5.1).
- **Registry auth** — no mTLS: a pull account + a publisher token (API key), standard login only;
  reference registry zot (§ 5.2).
- **Client certificates are a route's, enforced by the front** — a stack whose link must reject
  clients without a certificate terminates that link on the front, so the front checks it:
  `client_auth` on the route, the CA an install flag (`--client-ca`, a file kept in the install
  directory like byo's), as the CA is the operator's PKI, not the release's. It fails closed:
  without a CA, and in loopback mode (plain HTTP carries no certificate), the route refuses
  everyone rather than serving unauthenticated. One CA per install, not per route: a second PKI
  is a second front. The Kubernetes shape's front is the chart's ingress, so the key is the
  Docker and VM fronts'.
- **Another ACME CA is an install flag, kept like the client CA** — `acme` and `dns-cloudflare`
  default to Let's Encrypt; `--acme-ca URL` and `--acme-ca-root FILE` point the front's issuer at
  another directory (a private CA, a test server) because the CA an install trusts is the
  operator's, not the release's. The URL is a recorded value, the root a file in the install
  mounted read-only (as the client CA, a directory so Docker never makes one in a file's place);
  both go into the Caddyfile's global `acme_ca` / `acme_ca_root`, which fill in the issuer the
  mode writes, so no mode's issuer block is written twice. A root belongs to its CA: a new CA
  without one drops it. The same flag is how e2e-stateless proves issuance and renewal against
  Pebble, with no test-only path in the installer.
- **A route's login is the front's basic auth, its password a secret** — a console showing what
  users do needs more than a CIDR list, and less than an identity provider: `basic_auth` names a
  user and the secret (generated, or a secret input) holding its password, which the front
  checks after the allowlist and the client certificate, then strips the `Authorization` header
  so the upstream never holds the password. The Caddyfile holds the bcrypt hash, kept in a file
  of the install and made again only when the password changes: a salted hash made at each start
  would change the front's configuration digest and restart it every time. An empty password
  refuses everyone (fail closed); a rotated secret is refused, as the front holds one password;
  `forward_auth` beside it is refused, as both ask who the client is. A browser's prompt is the
  floor: a login page (a form and a session) is later work.
- **An application that trusts identity headers is never served without its authentication** —
  `forward_auth` took its address from an input alone, so the publisher could not make the
  service part of the product, and an empty input served the route open: right for an optional
  guard, an impersonation of anyone for an application that reads who the client is from a header.
  `service` names the stack's own, with nothing to give or to clear, and `required` closes the route
  while an operator's is not given, as an empty allowlist or password does. `uri` is the
  publisher's beside `service`: which profile of the service a route asks is the product's, not
  the operator's. The default of `address_input` stays open: an existing project's optional guard
  does not become a refusal by an upgrade. `lint` warns of another route to the same upstream
  that leaves a copied header in place, a fact of the spec alone. Rejected: warning of every
  unguarded route to a guarded route's upstream — a public path beside a guarded one is the
  publisher's choice, written in the same file, and the warning would teach to ignore it.
- **The Docker install is judged by its services, not by `up --wait`'s exit code** — compose's
  `--wait` fails once a one-shot service no other service waits for exits, whatever its code, so
  that refusal — and that one alone, the last line of its output, which compose prints only once
  it made and started every container, so the containers are this configuration's — is read
  again: every service running (healthy, when it has a healthcheck) or exited 0 is up, a
  healthcheck still starting is waited for (bounded), anything else fails with compose's error and
  the service named. Not compose's config hashes: a service with `env_file` never matches its
  container's label. A long-running service without a restart policy that
  exits 0 cannot be told from a one-shot, as on the VM's health gate. Its success is taken as it is: a prerequisite that failed fails `up`.
- **An L4 route binds every address, or one an advanced input gives** — two installs on one host
  may each need the same port (a relay and a controller on 443) on their own address. The address
  is the host's, never the release's, so it is an input; advanced, as only such a host sets it, and
  the many installs that never do are never asked.
- **Optional components are extensions; an optional service of the release is a profile** — an
  input turning a profile on made every optional component part of the core release: its images in every release and OS
  bundle, its sizing on every VM, its toggle in every chart. An optional component is its own
  project (`extensions:` in the host, `endpoint:` in the extension), published beside the host
  under its own name; the host takes its URL as an ordinary input, so configuring it is all the
  host's install owes it. The tip a host install ends with comes from the spec, so an offline
  install shows it; the registry is only asked whether the extension is published, under a short
  bound, and only its answer that it is not is said. On Kubernetes the endpoint is derived from
  the route's upstream (the chart exposes `<release>-<service>`), and it is given at the install
  (an upgrade keeps a recorded input). Installing the extension from the host's installer is later work.
  A profile stays for a service of the release itself, whose image ships anyway (a sidecar run
  only when its input is given, as an events forwarder pointed at an external collector): an
  input's `profile` turns it on while the input holds a value. The installer records
  `COMPOSE_PROFILES` in `.env`, so every compose call — the installer's, the host daemon's, an
  operator's in the directory — sees the same profiles, and it removes a profile's containers
  when the profile goes off, as `up` leaves them running.
- **L4 routes beside the front, not through it** — the front is HTTP (Caddy, h1/h2): a data
  channel of raw TCP or UDP, often with its own TLS, is published by Docker straight to its
  service, in the front's compose file so the project's own stays untouched. On the VM the
  service runs on the host's network instead: an L4 route is chosen for throughput and latency,
  and Docker's publishing costs both (a DNAT and its conntrack entry per connection, a veth hop
  per packet: measured at −4.4% requests and +4.5% CPU per request against the same binary run
  natively). The VM is the shape where Stowage owns the host and its firewall, so the port stays
  Stowage's there (listed, its allowlist in the input chain); a Docker host keeps the bridge,
  whose firewall and other tenants are the operator's. A container has one network namespace,
  so the service cannot also join the stack's bridge: the host itself is on the bridge (its
  gateway), so the stack reaches it there, its name mapped to the host's gateway in every other
  service (the front, and the one-off containers Stowage runs, included) and the firewall
  accepting from the bridges the ports it is reached on inside; it reaches the services it
  depends on by name, each at a loopback address of its own (two peers often listen on one
  port) where it is published on the ports it exposes — that traffic is the service's own, not its clients'. Rejected: an ipvlan
  interface beside the bridge (an address per install, which clouds drop unless they assigned
  it, and traffic the host's firewall never sees) — a candidate for an appliance's own
  interfaces on bare metal; a routed bridge (no NAT, but the veth hop and conntrack stay). No
  port is mapped on the host's network, so a route's port is its upstream's there. The route is declared
  rather than derived from compose `ports:`, which carry no name, no endpoint and nothing the VM's
  firewall could be told; so a service's own `ports:` is refused with a `kairos` shape and warned
  on Docker. The endpoint the stack advertises comes from an input, never from the host's own
  address, which behind NAT or on a cloud is not the one clients dial. No probe: a UDP connect
  proves nothing, and the stack's readiness is its health provider's. A route's source allowlist
  is the VM's alone: only there does Stowage own the firewall, so lint makes its input a `kairos`
  one rather than let Docker ask for a restriction nothing enforces. A service on the host's
  network is refused with a `kairos` shape for the same reason as its own `ports:`.
- **An L4 route's TLS by the front, by its own certificate modes** — a project serving a non-HTTP
  protocol over TLS would otherwise ship a terminator and a certificate lifecycle of its own,
  beside a front that already holds both. `l4.routes[].tls` has the front terminate it: Caddy's
  `layer4` app (caddy-l4, by its tagged release, in the front's own build) listens on the route's
  port, its `tls` handler serving the certificate Caddy holds for the domain, and `proxy` passes
  the plaintext on. caddy-l4's handler manages no certificate, so a domain no front route serves
  is a site of its own answering 404 over HTTPS: the canonical way caddy-l4 documents, which makes
  Caddy's automation obtain, renew and store it as any route's (`acme`'s challenges included), and
  `byo` load its files — one certificate store, one renewal, one `status` line, so a mode switch
  or a renewal reaches the route with no step of its own. `default_sni` is the domain, as many
  non-HTTP clients send no server name. The domain is an alias of the front on the stack's network, as
  a front route's is, and the front listens there on the route's port beside its own container port
  (20000 up): a service dialing the route needs no hairpin through the host's address. Where the
  front cannot answer that port inside, or the name is a passed-through route's address too, no
  alias is made and the name keeps the address it has outside, rather than lead to a closed port. ALPN is the upstream's: the front selects the route's
  declared `alpn` alone, and none without — Caddy's default (`h2`, `http/1.1`) would answer for an
  upstream that never negotiated, breaking an HTTP/2 client in front of an HTTP/1 service, and a
  protocol like PostgreSQL's direct TLS needs its own. A Caddyfile cannot write an empty list
  (absent is the default), so a front whose Caddyfile names the mark `stowage-no-alpn` starts
  from it adapted to JSON with the mark made `[]`, and refuses to start if the mark is left (served,
  it would refuse every client offering ALPN). The route's allowlist is the front's (a `remote_ip`
  matcher closing any other source before the handshake), not the firewall's: the front sees the
  client's address after Docker's DNAT on every shape, so one rule holds on Docker without the
  operator's consent and on the VM, whose input chain never sees a DNAT'd port (the forward-chain
  allowlists it once had were removed for the host-network routes). On the VM the upstream stays
  on the host's network, as every L4 upstream there, on a port of its own the firewall opens from
  the bridges alone; the front reaches it at the host's gateway. In loopback mode TLS is the
  outer proxy's, as for HTTP routes: the stream passes in the clear on the loopback address
  alone. On Kubernetes the chart owns ingress, so it gets the route's `tls` in its values and
  terminates it (a Gateway's `TLSRoute`). A client that has not ended its handshake in 60 seconds is
  closed (caddy-l4's own bound, kept). Rejected: a terminator service Stowage would add per
  route (a second certificate store and renewal), and the front exporting its leaf to the
  service (the key leaving the front, and the service's TLS stack judging it). Deferred: a
  connection bound (caddy-l4 has no concurrency limit) and the PROXY protocol to the upstream.
- **The host's network asked for in the spec, on both shapes** — some services must see the
  host's interfaces and addresses (a VPN daemon and the tun device it opens, a resolver bound to
  it, a transparent proxy, whose `SO_ORIGINAL_DST` on a bridge is Docker's DNAT target) and are
  no route at all. `services.<name>.host_network` runs one as the VM runs an L4 route's service,
  on Docker too: one model, so a stack works the same on both, its peers by name at their
  loopback addresses and the stack reaching it at the host's gateway. Its routes' ports are then
  its own on Docker as well: nothing publishes them, so no install-time move and no bind address,
  which nothing on Docker would enforce. The VM still runs every L4 route's service on the host's
  network unasked: the input chain is what enforces a route's allowlist and bind address there,
  and making the key the only way would also put those services on the host's network on
  Docker, where a fixed host port clashes with the host's other tenants. The front's domains map to the
  loopback there by default, where the front publishes; a server that refuses the loopback as a
  destination by design (a forward proxy's egress guard) is given Docker's `host-gateway` address
  instead (`front_hosts`), an address of the host's own that Docker resolves itself, rather than
  one Stowage reads off a NIC, which a cloud's NAT or a moved interface would make wrong. A
  dependency reached over a file (a socket in a shared volume, or one with no network) is no
  peer to publish: only one that shares nothing is warned unreachable.
- **Volumes in backups beside the dump, not in it** — pg_dump's archive has no room for files and
  its size is unknown until it ends, so a tar cannot hold it without a disk copy the VM never
  makes: each volume is an object of its own, named after the dump, uploaded first so the dump's
  presence marks a whole backup and listing and retention stay the dump's. Volumes are read live
  (stopping the stack for a nightly backup is downtime), which suits material written once — a
  CA a one-shot minted, a service's keys — not a second database; the database's own volume is
  refused. A restore stages every archive beside its volume's data before the database loads,
  and swaps the volumes only after the database swapped in, so a restore that fails anywhere
  before leaves all the data as it was.
- **Docker backups** — the VM's host daemon's code, run in the Docker installer's process for one
  command, the schedule a systemd timer of the install's own: no daemon stays on a Docker host,
  and nothing of the backup path is written twice.
- **Licence** — Apache License 2.0 (`LICENSE`). Dependencies used as binaries or libraries are
  compatible: Kairos, auroraboot, Caddy, Helm, oras, go-containerregistry, cosign, sigstore-go (Apache-2.0),
  age (BSD-3), rclone, qemu-img (GPL-2.0, run as a binary in its own image),
  PostgreSQL (PostgreSQL licence), go-diskfs (MIT), coder/websocket (ISC), OpenTofu and the
  `pjsalty/truenas` provider (MPL-2.0, run as the operator's binary and a provider it fetches).
- **Kairos VM** — the host daemon is Go inside `stowage` (one static binary, the same gates), run
  as a systemd service rather than a privileged container; the fallback after a bad upgrade is
  Kairos boot assessment, which the health gate marks good, rather than editing grub's
  environment by hand. The daemon's snapshots (status, the last job) cannot tell a client what
  happened between two reads across a reboot, so both writers also append to an event journal on
  the persistent partition, which a starting daemon closes (jobs lost, reboots that never came)
  and which a client follows from the number status gives. A job that reboots at its end
  journals that end, carrying the reboot, in the same append as the reboot's entry and before the
  reboot runs: one answer says the appliance is about to restart, and a job is lost only to a
  reboot it did not ask for. A client tells a job by its start (every 202 carries it), never by
  kind and target. The VM's verbs follow a job to its end and stop there, at the reboot a job
  done scheduled: they run on the VM, which that reboot stops, so following it would only end in
  being killed by it, and any verdict they gave in between (the daemon gone, a signal) would be a
  guess. The reboot's outcome is the journal's — another boot's `boot.started`, a
  `reboot.cancelled` naming the job (a rollback's says whether the boot assessment was put back),
  the gate's `boot.judged` — on the VM, read after the boot by `status` and `events` (`events
  --follow`, run on the VM over its socket, ends with the reboot). The API is served only on the
  VM, on its operator socket and the app socket mounted into the stack's services: such a service
  (and what it serves to clients off the VM) reads `GET /v1/events` again once the VM is back, from
  the number it held, the journal having kept its entries across the reboot. A job's end or loss once read is the answer whatever happens
  next — a signal that stops the follow, or any failure of the next request, as a daemon torn
  down by the reboot may answer an error or a cut body before it stops answering (done is done,
  failed fails, lost is lost); an interrupt before it is never an outcome. Each request, the
  follow's and `events --follow`'s, is bounded by its wait and a margin (a daemon that takes a
  request and never answers is one that does not answer). A job's end in the journal answers a
  follower whose job was replaced in the slot, or whose daemon stopped, before it read the job
  again; the daemon serves only its current job's log, so such an answer says the last lines were
  not read. The line a verb ends with counts the drain down only when `GET job` told the end: an
  end read from the journal was written some of the drain ago. It never says the reboot is under
  way: a daemon that stops answering after the end was read may be one whose request bound
  expired, or one restarted in the drain (which journals `reboot.cancelled`). The boot a reboot leaves is its
  `reboot.scheduled`'s, the boot a job ran in its `job.started`'s, and two boots are told
  apart only by two ids read — an id not read is never another boot, nor the same one. A job's
  start and a reboot's scheduling take their boot id from the very record their append leads
  with, so an entry never names another boot than its append's `boot.started`. A status, or a
  202, whose journal could not give a number gives none (`events` null, `events_error` why)
  rather than 0, which would replay the journal as new; a follower then reads the job's log alone
  and says so.
  A long-lived writer (the daemon, the gate) keeps its boot's record once a read of it succeeds,
  and reads again after a failed one, at most once a minute (the read touches several files, and
  every append asks for it); the boot id and Kairos's marks are read where the
  installer's options say, for the daemon and the gate too. The scheduled backup reads its
  settings once the slot it waited for is free, woken by the running job's end, and starts only
  at the slot generation (claims and ends counted) it read them at, else reads them again. Every writer that knows its boot puts the boot's
  `boot.started` before its first entry in it, and the journal's state keeps the last boot
  recorded and the floor a rotation leaves (written before the rewrite: over-claiming entries
  gone is safe, the reverse is not), so neither depends on the entries a rotation keeps; an
  answer carries the floor, and a client moves past it, so a truncated answer cannot be asked
  for twice. The scheduled backup waits (bounded) for a running job rather than lose its day to
  a short one (a verify). A check that may outlast a client's
  deadline (backup verify) is a job, so its answer is never lost to a hop that gives up. A VM is created by an OpenTofu root of the operator's, from
  `vm seed --json`, or by hand from `vm create`'s files.
- **Kairos release on the VM** — the bundle is built before the release is published and serves
  every channel it is promoted to, so its `<short>-stow` carries the manifest without its
  publication (`bundled.json`: no channel, tag, number, date, yank or artifact beyond the images),
  and the channel a VM follows is recorded at its install. The VM's install is the Docker shape's,
  run at boot against the OS's release, so upgrade and rollback have one implementation: an A/B
  upgrade's boot upgrades the install (snapshot, kept previous release); a boot of the replaced
  release goes back with the newer `<short>-stow`, which knows the newer schema. Choosing the slot
  (going back by hand, the fallback after a failed boot) is the health gate's.
- **Health gate** — Kairos's GRUB boot assessment decides the slot; the gate is its judge. Stock
  Kairos marks an upgraded boot good as soon as userspace starts, which catches a kernel that
  does not boot but not a release that does not become ready, so the bundle installs Kairos's
  `08_grub.yaml` without that step (checked against kairos-init's file by hash at build, so a
  `kairos_init` release with another file needs the copy re-derived) and the
  gate clears the marks once the install is healthy; unhealthy, it reboots and GRUB falls back.
  The trial is GRUB's own mark (enabled *and* attempted), so a boot GRUB did not mark never
  reboots: no loop. kairos-agent points the one-shot `next_entry` at the active entry after
  every upgrade, which stock Kairos's assessment skips (it marks only a boot with no entry
  selected); the bundle's copy also marks a boot of the active entry selected so, else no
  upgraded boot would be on trial (so, while a failed attempt is marked, a one-shot `cos` falls
  back too). The fallback sticks (the marks stay) until the next upgrade, whose job clears
  the attempt so the new system gets its own trial. `rollback` by hand sets the same marks and
  reboots, rather than a one-shot `next_entry`: a one-shot would boot the newer system again at
  the next reboot, the OS and the install then apart. Before falling back, the gate runs the
  rollback the passive system's boot would run, dry: at a rollback barrier (or a previous release
  that does not read the newer schema) that boot would refuse, and nothing would serve, so the
  gate keeps the failed system — marked good, the reason recorded with its diagnostics — a
  degraded release being better than none. The probe reaches the health service at its
  container's address from the host, on a network that is not `internal: true` (the host has no
  route into one), so no probe image is needed.
- **Firewall** — nftables, as the OS bundle starts Docker after it. The ruleset is a table of the
  project's own, flushed by itself, never `flush ruleset`: Docker's iptables-nft chains live in
  their own tables and a reload must not drop them (nor may `nftables.service` restart, whose stop
  flushes everything). Input drops by default; Docker's published ports are forwarded traffic,
  which it leaves alone, so the front's ports are opened in input for what reaches the host
  itself (the userland proxy), from a runtime file each start writes, as the ports are the
  install's, changed by a re-run. SSH's sources are the cloud-config's (`--ssh-allow`), a file
  replacing the bundle's open default, so a VM made by hand is never locked out. They change
  after the first boot through the host daemon (`ssh-allow set`), under `network set`'s revert
  window, as a wrong list shuts the operator out as a wrong address does; its record (in `/usr/local`, kept
  across boots, where `/etc/nftables.d` is not) then outranks the seed: the seed's step still writes
  its sources at every boot, and an image unit after the boot stage writes the record's over them,
  rather than the seed being read again (a cloud-config is frozen at `vm create`) or skipped (the
  image's open rule would then stand until the daemon starts). Being the image's, the unit serves
  a VM seeded by any release. It is not ordered before sshd: Ubuntu's sshd is socket-activated,
  `ssh.socket` comes before `sockets.target` and so before `basic.target`, which every plain
  service (the unit among them) follows: ordering the unit before it is a cycle. The window from
  the firewall's load to the unit is the one the seed's own step has always had; a record that does
  not read fails the unit, the seed's sources (or the image's rule) left, rather than closing SSH
  to every operator. Every writer of a file the firewall includes holds one lock from its writes to
  its load's end (`nft -f` reads the includes as it parses and commits whole: two loads overlapping
  would let the older view win). One parser takes both lists. The verb runs over SSH, so
  it is a change made ahead of an address change (old and new sources together), never a way back
  in: that is the platform's console. On a cloud the VM
  answers on a public address from its first boot, so `vm create` defaults SSH's sources to this
  machine's public address (asked of a plain-text echo service, the one fact it cannot see from
  here behind a NAT), and refuses rather than open SSH to the internet when it cannot learn it.
  A cloud's network firewall is the platform's, in front of the VM's: the seed's `firewall`
  (`ssh_sources`, `open_ports`) is what the VM's own opens, for a root to make one matching it.
  `open_ports` carries each L4 route's allowlist as the seed is given it, so the platform's rule
  is narrowed too (defence in depth: an admin route is not held by the VM's firewall alone); the
  rule is fixed when applied, as the VM's later changes do not reach the root, so the VM's own
  firewall stays the one that follows a re-run's allowlist, and a narrower platform rule then
  fails closed. A cloud's disk image is the release's, not a VM's: `ship --disks` registers it
  once (`cloud_publish`), and the seed names it. The route's service is on the host's
  network, so its traffic meets the input chain, which drops by default: the allowlist is an
  input rule under /run, and a boot drops the port until the install's start writes it again
  (fail closed), though Docker restarts the service before that start. A bind address is a
  destination match there, as nothing binds the port for the service. A service's TPROXY keeps a
  packet's destination (a remote host's), so the input chain's drop would take it and no accept
  of the service's own table can override a drop of another: the VM accepts what the kernel
  hands a transparent socket (`socket transparent 1`, which the VM's kernel allows in an input
  chain; the OS bundle's build fails without its module), on the roles the service names alone, as its listeners bind every address and an
  unrestricted match would open their own ports on every interface. REDIRECT, the alternative,
  tracks every connection, which a gateway pays in throughput.
- **Forwarding past Docker's FORWARD policy** — Docker sets `ip filter`'s FORWARD policy to DROP
  (and `ip6 filter`'s where its `ip6tables` is on), and a base chain's accept ends that chain alone, so the VM's own forward chain
  cannot let through what Docker's drops: the accept goes in `DOCKER-USER`, Docker's place for
  it, which exists with its iptables backend alone (the VM's). A chain of Stowage's own, jumped
  to from there, holds the rules, replaced in one `iptables-restore --noflush` transaction, so
  a start never leaves a moment without them and a role taken out of the spec loses its rules.
  The accept is narrow — the declared role out of the declared one, the replies back — and
  leaves the judging to the stack's own table, which decides and masquerades what it forwards.
  Rejected: Docker's `ip-forward-no-drop`, which would forward between every interface of the
  VM.
- **What the VM forwards is the VM's own rule, both families** — the accept above lives in
  Docker's chains, which drop on IPv4 always but on IPv6 only where the engine's `ip6tables` is
  on: relying on the engine's policy left a VM forwarding IPv6 open to a neighbour routing new
  flows through it, into a role or back out. The VM's own `inet` table's forward chain (ahead of
  Docker's) therefore drops what is forwarded between the host's own interfaces unless it is a
  declared `forward` pair (written by each start, under `/run`, so a boot forwards nothing until
  the install's start) or a reply, and leaves Docker's bridges' traffic to Docker's chains:
  matched by their names (`docker0`, `br-…`, and the names the stack's networks give theirs, its
  external ones' as the engine reports them, written by each start on the persistent partition so
  a boot reaches the containers Docker restarts before the start), never by the device's kind,
  which would let any bridge on the VM route between its interfaces: one rule set for both families, whatever the engine. A drop in a base chain is
  final for the packet, so the engine cannot undo it; an accept there ends that chain alone,
  which is why the IPv4 accept stays in `DOCKER-USER`. Rejected: a table of its own hooking
  forward with `policy drop` for the roles' devices alone (a second table to keep in step, and
  any other interface left to the engine's policy again); Docker's `ip6tables` setting (the rule
  left to the engine again). The front's holds (`front.interfaces`) live in a base chain of
  their own, `hold`, at a priority ahead of the forward chain: an accept in a base chain ends that
  chain alone while a drop is final, so the forward chain's accepts (a named bridge's, a reply)
  can never let through what a hold drops, whatever order its includes load in; the holds name
  every bridge of the stack's (`docker0`, `br-…`, the named ones) as destinations. Their file is
  on the persistent partition, so a boot holds the front before the install's start; after a
  rollback and a re-upgrade a boot may load an older start's holds until the start rewrites them,
  which only ever drop.
- **One confinement for every service Stowage adds** — the stack's operator trusts Stowage's
  services as little as the project's: the front, the provision hook, the schema check and a
  handoff's step run with no capability, no privilege gain and a read-only root, a writable path
  each named (`/tmp`, a volume). The front runs as a user of its own: its ports under 1024 are
  bound as its network namespace lets any user (`net.ipv4.ip_unprivileged_port_start=0`, the
  engines' default made explicit), never with `NET_BIND_SERVICE`. Rejected: listening on high
  ports in the container and publishing the low host ports onto them, because the stack's
  services reach the front on the stack's network at the port a route's URL names (443, or the
  moved one) and Caddy's redirect names its own HTTPS port: both would break; a capability with
  a non-root user (a file capability on the binary, or ambient ones). The front's binary carries
  no file capability (its base's is taken off at build, and checked): with every capability out
  of its bounding set, the kernel refuses to exec a binary whose file capabilities it cannot
  grant. Stowage adds no service on the host's network: a project's service there (an L4 route's
  upstream on the VM) keeps its own settings, as on any other network. A hook runs as its
  image's user when the image declares one other than root, else as uid 65534: root is never
  given, and an image that needs it fails the hook, the failure naming the fix (the image's own
  `USER`) — the image is the project's, and what its program needs it states there. Refusing a
  root image outright was rejected: most images declare no user and run fine as one.
- **The front's files go in as its user; root only changes owners** — the front's user is 65532,
  or the uid the project gives the volume it publishes its CA in (one user for both rather than a
  second owner of a project's volume; uid 0 refused: the front never runs as root). The
  Caddyfile (0600: the logins' hashes) and a byo certificate are the installer's user's alone, so
  the front mounts nothing of them: at each start the installer, which alone reads them, gives
  them on standard input to a run of the front's image as the front's user with no capability,
  which writes them into its volume. A link the front left there then leads nowhere that user
  could not write anyway. Rejected: copying as root through paths in a volume the front owns,
  however carefully — a rename between a check and its use leads root's write elsewhere. Root
  runs only for what that run cannot do, with the front stopped (so nothing races it) and the
  capabilities to change owners and reach 0700 directories alone, off the network: it gives the
  front's user its volume when a file in it is another's (an upgrade from a front that ran as
  root keeps its certificates and its local CA), and the published CA's directory when root
  holds it (Docker's owner of a new volume). A directory another uid holds is refused by a run as
  the front's user before it writes anything (the first, before anything is stopped, or the one
  judging again after a front of another user was stopped), with the exact `chown` that gives it
  to the front and the project's declaration of the uid holding it — never taken from a uid whose files it may be, and with no record of
  earlier gives to reason about across releases (the simplest rule: refuse, naming the fix; a
  rollback or a changed declaration over such a directory is the operator's one command). A
  front running as another user is stopped and the volume judged again, as what it wrote
  meanwhile would be another's; a front the step stopped stays stopped when the start fails, as
  any failed start leaves its stack. The step runs at every start (a container run, about a
  second): only a container tells who owns what is in a volume. It runs before the stack's
  containers are made when the front's volumes exist and no volume awaits its uid (else after,
  so it judges what the volume helper left), so a start whose volumes exist recreates no
  container early. The volume helper and the backup runner are one-shot containers acting on
  volumes of any owner, no service of the stack, each with the capabilities it needs alone: the
  volume helper `CHOWN` and `DAC_READ_SEARCH` (a recursive chown through any owner's
  directories), rclone `DAC_OVERRIDE` and `DAC_READ_SEARCH` (its configuration, the operator's on a
  Docker host where a non-root operator runs the backup), the runner's shell `CHOWN`,
  `DAC_OVERRIDE`, `DAC_READ_SEARCH`, `FOWNER`, `FSETID` and `MKNOD` (archives read, and restores
  written back, with every owner, mode, set-id bit and device node).
- **A port opens where something serves on it** — the firewall and Docker's publishes followed
  the front's existence, not what it serves, so a front terminating L4 routes alone opened 80
  and 443 in every TLS mode and answered 404 there. One rule decides the front's ports from what
  serves on them (its routes behind TLS: both; L4 routes alone: HTTP's in `acme` mode, its
  challenge, else none), read by the VM's firewall, the compose file, the install's port checks
  and the cloud modules' `open_ports` alike, as a plaintext L4 route's port opens while its
  service runs (one the front terminates is the front's, a listener whatever its upstream). In
  `acme` mode a front publishing HTTP alone turns off the TLS-ALPN challenge, which would fail on
  the unpublished HTTPS port before HTTP-01 is tried. So does one beside an L4 route on TCP 443,
  where that challenge reaches the route's service. That route also settles which port clients
  reach the front on: with `acme` a moved HTTPS port is taken to sit behind a forward of 443, which
  cannot be when 443 is another service's, so the URLs name the moved port. The spec's route
  decides it, read in one place (the URLs, the sites, the aliases, the redirect): no flag says
  whether a forward exists.
  The ports are still recorded (a later release serving on them takes them back, checked free
  then): no second set of flags. Rejected: computing the front's ports apart in each place, which
  is how they had drifted.
- **An L4 allowlist on a Docker host** — Docker publishes a port with a DNAT before any filter
  chain the operator owns, so the host's input chain never sees the connection and the allowlist
  goes in `DOCKER-USER`, the one place Docker leaves for it, applied only once the operator
  consented, as the gateway's other declarations are. The match is the connection's original
  destination port (`conntrack --ctstate DNAT --ctorigdstport`), not the packet's, which Docker
  rewrote to the container's: a container's own outbound connection to that port is not
  translated and never matches. A chain of its own beside the forwarding's is replaced whole at
  every start, as nothing checks its content otherwise, and at boot before Docker, as Docker
  restores the containers' ports before any start; a list that does not read drops every source
  of its ports. The boot's unit is ordered before Docker but never required by it: a failure of
  iptables itself there must not keep every other stack of the host down, so the routes wait for
  the install's start then. IPv4
  alone: Docker's userland proxy carries IPv6 clients past every chain whenever the container's
  network has no IPv6 (and with the engine's ip6tables off), so the route is published on IPv4
  alone rather than filtered on a path that may not exist; an engine sending nothing through
  `DOCKER-USER` refuses the start. A service on the host's network is not translated, so
  `DOCKER-USER` never sees its clients: see the next decision.
- **An L4 route on a Docker host's network** — a route to a service on the host's network
  (`host_network`) meets the host's input hook alone, so its allowlist and interfaces go in an
  nftables table of the install's own, `inet stowage-in-<digest>`, applied once the operator
  consented, as the gateway's other declarations are: a base chain on `input` at priority
  `filter - 1` with `policy accept`, drop rules and one accept of replies, the canonical shape of
  a tool holding ports on a host it does not own (fail2ban's, Tailscale's, kube-proxy's own
  chains first in input). It only narrows: an accept in one base chain ends that chain alone and
  never overrides a drop in another, so the host's own firewall still judges what it lets
  through. Replies are accepted by a first rule (`ct direction reply accept`) rather than
  excluded from each drop by `ct direction original`: a packet conntrack does not track (a raw
  table's `notrack`, common for a resolver's udp/53) matches neither direction, and would pass
  every drop. A table rather than a
  jump from the host's `INPUT`: no jump for a host firewall's reload or `iptables -F` to flush,
  no ordering against its rules, and one `nft -f` transaction replaces it whole, IPv4's and
  IPv6's rules together (no half-applied family: a list holds both families, which nothing on
  this path publishes on IPv4 alone). Each rule leaves alone what is not a client of the route: a
  packet to an address that is not the host's (a transparent socket's TPROXY traffic, whose
  destination stays a remote unicast one: `fib daddr type { local, broadcast, multicast }` judges
  the host's own addresses and the broadcast and multicast ones a socket bound to every address
  receives too), a reply to the host's own connection (the first rule), the loopback
  interface and the containers' bridges (the stack reaches the service at the host's gateway, as
  the VM accepts its bridges). The bridges are matched by name: `docker0` and `br-*` as Docker
  names its own, and the stack's named ones, so a bridge Docker makes after the load (a first
  start's networks, the boot before Docker) is left alone without a reload. A name is no proof:
  a host link so named that is no bridge of the engine's (a host bridge `br-lan`) gets rules of
  its own that judge it, read at each start against the engine's networks, and at boot, before
  Docker made any, every such link is judged; the stack's named bridges are recorded in the
  install's directory, which survives the boot, so its containers on them are left alone from the
  boot on. A role's device the table would leave alone (the loopback, a named or engine bridge)
  refuses the start: the route would be open through it. Rejected: exempting the engine's bridges
  by their exact names alone, unknown before the first start's networks exist and at boot. It fails
  closed: a family the list has no prefix of, an empty list, a role no NIC plays and values that
  do not read drop. Two installs' tables would hold the intersection of their lists on a shared
  port, so a shared port is refused. A rollback to a release whose Stowage does not know the
  table would leave it loaded with its last list: the newer installer, which runs the rollback
  until it hands the install to that release's own (finishing one that stopped too), deletes it
  first; without a record of the table nothing was loaded, and nft is not run (a host may have
  none). On Kubernetes Stowage creates nothing in the cluster, so the
  route's allowlist is the chart's or the cluster's: lint warns until the publisher lists the
  route in `shapes.kubernetes.guarded` or `unserved`, as a front route's guards (a values map of
  the sources for the chart to read is deferred).
- **A tun role's device** — a role's name is a device's on the VM (its NICs are renamed to their
  roles), so it takes no `-`; a daemon that names its own tun device cannot be renamed, so the
  role names it (`device`) and keeps its own name in the spec's references and messages.
- **Host records on the VM** — the VM's `/etc/hosts` serves the host and resolved
  (not on a VM with uplinks, whose resolved answers the containers); a container
  resolves through Docker's DNS, which reads the upstream servers and never that file, so the
  start gives the stack's containers the same records as `extra_hosts`, read from the file the
  seed writes at every boot.
- **Creating a VM** — one entry, `<short>-stow vm create`, in the order an administrator decides:
  the platform (it decides the disk format, the cloud-config's medium and whether OpenTofu can
  create the VM), then the machine (host name, administrator and SSH key, network), then the
  product (the install's own form, its TLS mode and inputs, without secrets), then a review. The
  medium follows the platform and is never asked: a NoCloud seed ISO for a hypervisor (Kairos's
  cdrom datasource), the user-data field for a cloud (each cloud's datasource in Kairos's list;
  the bundle adds Scaleway's, which Kairos leaves out though its datasource library has it, so its
  build fails when that list no longer reads as expected). The cloud-config holds only Kairos stages
  (applied at every boot, as `/etc` is not kept; the host name and networkd's DHCP identity in
  `initramfs`, before networkd sends a DHCP request, the rest in `boot`, the recovery system's
  host name again first) and a settings file the boot installs
  from, so the first install is the operator's `install` with no terminal; the VM's boot waits
  for the cloud-config's stages. The administrator logs in by SSH key only and has passwordless
  `sudo` (the cloud images' default): no password ever travels in user-data. Secret inputs are
  never in it: the install waits for them, given over SSH. kairos-init's SSH hardening is read
  from the image's `/usr`, not `/etc/ssh`: `/etc/ssh` is persistent state that each boot fills
  from its image without deleting, so a drop-in from a newer image (Kairos 4.4's post-quantum
  key exchange) would reach an older release's sshd after a rollback, which then does not start.
  The image's own settings that differ from that drop-in sit beside it in `/usr`, named to be read
  first (sshd keeps a keyword's first value): root's login is refused, where kairos-init allows it
  by key, because a cloud's datasource writes its metadata's SSH keys for root (on Scaleway, every
  key of the project). A rollback to an image built before 0.33.2 reads that image's `/usr` and
  allows root by key again; Scaleway's images start at 0.33.2, the first whose bundle builds. The
  build asserts sshd's effective settings (`sshd -T`), and a unit test reads the image's drop-ins
  with kairos-init's (a copy of the pinned release's, in testdata) in sshd's order, so a setting
  the drop-ins would not give fails `make check` before a build does.
- **Stowage owns no infrastructure state** — a VM is created by an OpenTofu root of the
  operator's, never by Stowage: `vm seed --json` prints what the VM needs (its disk by digest and
  per platform, the seed, its NICs, its size, what its platform's firewall lets through, the
  one-time host key's line), and the provider (`norvexlabs/stowage`, its own repository) reads it
  (`stowage_vm_seed`) and waits for the install; the platform's own provider makes the VM, and
  OpenTofu holds the state, its lock and its interruption. Each platform is a complete example in
  the provider's docs, which the operator copies; published per-platform modules may follow.
  Rejected: modules embedded in `<short>-stow` and applied by it with a state of its own — a second
  owner of the VM beside any root the operator keeps, recovery logic (locks, interrupted applies,
  drift refusals) OpenTofu already has, and every platform's provider pinned into Stowage's release. The size and firewall the seed
  carries are computed by the code that sized and fenced those VMs, so a root makes the same VM.
  The verbs that still reach a VM over SSH from the operator's machine (`vm host-key`, `vm kit`)
  take its host key on the command line (`--known-hosts-line`), as nothing records it.
  TrueNAS's provider (`truenas/truenas`) cannot yet put a file on the host or convert an image
  into a zvol: those are `<short>-stow vm truenas import-image|seed` (Go, the JSON-RPC API and
  `/_upload/`), run by the TrueNAS example's create-time local-exec steps — a stopgap listed in TODO.md until that provider covers them. Each is safe to
  run again, as a failed create-time provisioner taints its resource: `import-image` records the
  image in a ZFS user property of the zvol (`org.stowage:image`, `importing:` while it writes),
  so a re-run skips a zvol holding the image, resumes one it began, and refuses one holding
  anything else or used by a VM's device — never overwriting data it did not write. Without the
  property, a zvol is empty only while its `logicalreferenced` (bytes before compression) is at
  most what a zvol never written shows, measured each run on a reference zvol made beside it and
  deleted, not a constant (one ZFS release's value is no other's): its compressed size cannot
  tell, as a mostly-zero filesystem compresses below any bound worth setting. Runs overlap — a
  root's parallel resources, a tainted one applied again, two operators — and point-in-time
  checks (a job list, the mark read once before an hour-long upload) let two of them write one
  zvol or one staged file. So the reference zvol is also the run's lock: made at the start, held
  to the end, its creation atomic on TrueNAS (a name that exists is refused), its nonce naming
  the run. No run takes over another's lock, whatever its age: a takeover reads, then deletes, and
  between the two the lock may have changed hands, while a lock left by a run cut off is rare
  and its owner's jobs are visible on TrueNAS — so the refusal names the lock and the jobs to
  check — no `tofu apply` or `import-image` of that zvol on any machine, and no TrueNAS job of
  it — and the operator deletes it. With that, a run deletes only a lock whose run property it
  read as its own (recursively: the property proves it Stowage's, and a periodic snapshot must
  not pin it), and between its read and its delete the lock stays its own; an operator deleting a
  live lock against the refusal's conditions voids the exclusion, which nothing here can restore.
  The refused runs succeed on the next apply. The image is opened before the lock is taken, so
  a missing one leaves nothing behind. The image is read
  once, hashed as it is sent, under a name of the run's own and of the zvol's (emptied after, as
  the API deletes no file; only once the upload began), so the bytes converted are the bytes checked, and a wrong digest
  costs one upload; the mark, the zvol's devices and the lock are read again before the zvol is
  marked, so nothing that changed during the upload is written over. A convert is never aborted:
  TrueNAS's abort cancels the job's coroutine and marks it ABORTED while the thread running
  `qemu-img` writes on, hiding the writer. So only SUCCESS and FAILED end a convert (the
  middleware fails one once its `qemu-img` has exited: the process is waited for as its block
  ends): a convert cut off is waited for, a SUCCESS then marks the zvol written (the cut-off a
  warning), and one in any other state — still running, ABORTED, gone or unread — keeps its lock
  and staged file, named for the operator. A convert call whose answer was lost looks for its
  job (its source names the run): none means nothing ran, and the run ends as any failure does. TrueNAS queues one convert behind the
  running one and answers a further call with the queued job, so the job handed back is checked
  to be the run's own before it is waited for.
  vSphere's provider (`vmware/vsphere`) cannot power a VM off (`power_state` is read alone, and its
  update powers the VM on). A VM's power is a hypervisor operation, which needs the hypervisor
  alone, so the OpenTofu provider's `stowage_vm_power` does it natively (from provider 0.17.0), an
  in-place update, as stowage-deploy's power plans need: no installer, so a VM seeded from any
  release is powered the same way. It speaks vCenter's REST API with the standard library alone
  (four calls, no SDK), reads the environment `vmware/vsphere` reads, and acts on a VM only once the
  VM its moid names shows the BIOS UUID given: a moid is reused when a VM is registered again, the
  UUID is the VM's own. Off is the guest's shutdown first (VMware Tools, which the OS bundle runs),
  one budget for the Tools to come up and the guest to shut down, so a run again after one cut off
  waits for the shutdown under way rather than pulling the plug; forced once the budget runs out,
  as a power plan must end with the VM off. `<short>-stow vm vsphere power` does the same from the
  installer, which provider 0.16.0 ran; it goes once that provider's power is proven on a live
  vCenter (TODO.md).
- **The app's access to the host** — the daemon serves its whole API (the reference app drives
  status, updates, upgrade and power from its console) on a second socket, which only the
  services the spec names mount, in a directory a container cannot write; every request carries
  its service's own token, generated on the VM and recorded with the install's secrets, which reaches
  the groups of routes the spec gives that service: a service that feeds a set cannot power the VM off,
  and the journal names the service of each change. The groups are few and follow what a route can do
  (read, feed a set, back up, re-address, replace or stop), as a list of routes would break at each
  route renamed; the list form gives every group, a later Stowage's included, for a console that drives
  the whole VM. The groups are the installed release's, as its stack is what holds the tokens, whatever
  the OS's release says. A socket rather than a TCP
  port on a compose network: nothing listens on the network, and no service the spec does not
  name can reach it.
- **VM backups** — the dump is taken inside the database service, so `pg_dump` is always the
  server's own version and the runner carries no PostgreSQL client; age encryption is done in Go
  by the host daemon (filippo.io/age), to public recipients only, so no key on the VM decrypts a
  backup; the runner is rclone alone, a Stowage recipe built by `ship` like the front and
  preloaded, so a VM without internet runs it. The dump streams through the pipe and never lands
  on the VM's disk; a backup counts only when the destination holds the bytes sent. The settings
  are host-owned, on the persistent partition, set over SSH (or the app socket): the rclone
  config holds credentials, which a cloud-config must not carry. The rclone config itself is the
  operator's alone: rclone runs as root on the host's network, and its options name programs it
  runs (sftp's `ssh`, the `*_command` options, S3's `credential_process` read from a credentials
  file the config names), a set no list of refused options keeps up with, so the app socket gives
  none, not even the saved one back (an answer to whether a config is the saved one would let the
  app test guesses of its secrets). The destination, the recipients and the retention are the
  operator's too unless it opens them: an app's token leaked, each alone could lose every backup
  kept (moved, encrypted to another key, or pruned), where the schedule and the profile only
  change what the next ones hold, each change in the journal. `backup remove` deletes one by name, the operator's alone, what makes
  it a backup first (its dump or manifest), so one cut half-way is no backup and is finished by the
  same command. One is the last, and wants `--last`, unless another left is one this install restores
  for certain (it recorded its digest, from the release it runs, every row): one question, no ranking of
  backups, as a flag asked too often costs nothing and one not asked costs the data. Retention prunes by the
  profile's own file names (`<name>-<profile>-<UTC time>-…`, a profile being letters and digits),
  never another project's in a shared destination. The backup before an upgrade warns rather
  than refuses, as the boot dumps the database locally before it migrates anyway. `restore`
  streams the object back through the runner and age into `pg_restore --single-transaction`
  loading a new database beside the live one (owners and privileges kept), swapped in by renaming
  once it loaded whole: nothing on disk, nothing left of the replaced database, and a failure
  leaves the database as it was. The provision hook runs on the
  restored data; an install given `--secrets` waits for it before running the hook at all. The key comes on standard input
  for the one run and is never kept: the VM holds no key that decrypts a backup. A backup
  restores onto the release it was taken from (its name carries it), whose schema it holds.
- **No internet (air-gapped sites)** — a site without internet runs its own registry, a mirror
  with its own certificate authority. A release crosses the gap as one file:
  `<short>-stow mirror export` pulls the channel's latest release with the pull account — its
  manifest and signatures, every image, the installer, the chart, the OS bundle and its disks,
  all by digest — into one OCI-layout archive, and `<short>-stow mirror import <file> --to
  <registry/prefix>` pushes it into the mirror with the site's own credentials, by digest, under
  the tags it was published with. Digests do not change, so the signatures still verify and the
  mirror needs no re-signing. The operator, who has `<short>-stow` but not `stowage`, does both.
  Every shape pulls from the mirror and trusts its CA, given at install time: the Docker
  installer's `--registry` and the Kubernetes `--image-registry` with a CA file; the VM's
  cloud-config settings carry the mirror and its CA (a public certificate, not a secret), which
  the boot adds to the VM's trust store at every boot, so `<short>-stow`, the host daemon and
  `kairos-agent upgrade` pull from it. `vm create` downloads the disk from the mirror as well.
  The first install needs no registry at all — the Docker shape with `--offline`, the VM because
  its images are preloaded — and updates and upgrades come from the mirror.
  The archive is the standard OCI image layout as one tar (`oci-layout`, `index.json`,
  `blobs/sha256/`), so skopeo and oras read it too; each top-level manifest names its tag
  (`org.opencontainers.image.ref.name`) and its repository under the prefix
  (`dev.stowage.repository`) — the layout's own annotation holds a tag only, and one archive
  spans several repositories. Export streams blobs straight into the tar and import reads the
  tar in place (one pass for the offsets, then section reads), so neither needs room for a
  second copy of a multi-gigabyte disk; both check every blob against its digest. The CA is
  trusted where each client reads it: `<short>-stow` adds it to the system's roots for its own
  reads; the Docker installer records it in the install and writes it where the Docker daemon
  reads a registry's CA (`/etc/docker/certs.d/<host>/ca.crt`), since the daemon pulls the images —
  refusing, with the root command, when it may not, and never replacing another CA there; the
  VM's cloud-config adds it to the OS trust store (`update-ca-certificates`) at every boot, which
  `kairos-agent` and the host daemon read; on Kubernetes the nodes pull, and their runtime's
  trust is the cluster owner's, so the installer takes the CA for its own reads only. OpenTofu's
  provider comes from a provider mirror the operator configures (documented, not carried in the
  archive: it is the operator's tool, not the release's).
  The import checks the archive's release (and each yank it carries) against the importing
  `<short>-stow`'s keys before it pushes anything, reading the signatures from the archive with
  the install's own verifier (`sigverify`, the archive read as a registry): an install would
  refuse a release unsigned in the mirror anyway, but only after a tampered or foreign archive
  had filled the mirror and moved its channel's tag. The release names every other manifest by
  digest, so checking it covers them, as an install's check does.
- **Secrets** — the same rule on every shape: `<short>-stow` generates the generated secrets
  (`secrets[]`) at the first install, on the target, and they never travel; the secrets an
  operator supplies (`secret: true` inputs: a mail provider's password, a third party's API key)
  are given to the install (form, `--set`, `--answers`; on the VM over SSH). Both stay in the
  shape's own store in clear, guarded by permissions: the `.env` (root-only, 0600; on the VM on the
  persistent partition), the release's Secret on Kubernetes (etcd encryption is the cluster
  owner's). No secret travels in cloud-config, which carries the SSH key and the install's
  non-secret settings only (the pull account is the one `<short>-stow` carries): cloud-config is
  readable from the seed on the hypervisor's storage and, on a cloud, from the metadata service.
  Disaster recovery: `secrets export` writes the secrets encrypted to the operator's age keys
  (age, the backups' tool; no private key on the target), and `install --secrets` / `vm create
  --secrets` take them back decrypted, the VM's over SSH as every secret (its settings only say
  the first install waits); then a backup is restored. Kubernetes writes and takes the same file
  (`k8s secrets export`, `k8s install --secrets`): one format, so a file restores on any shape
  where its keys apply; its hook's wait is a label on the outputs Secret, which `k8s provision`
  removes, as the cluster keeps no install directory for a marker file. The export also carries
  what the install was given beyond its secrets (`given`, the `--given` file's shape: its other
  inputs, the `byo` certificate, key and CA, the client CA), as a kit is single use and a machine
  made again takes none; taken back, it is `--given`'s material under the flags, and what the
  release no longer takes is left out, never refused, as a secret it no longer declares is. The
  front's recorded mode and ACME directory go beside it (`front`), not in `given`, a kit's format
  whose issuer never picks the target's mode; without them a machine made again would take the
  mode its domains pick. So a
  seed may await an export with `--tls byo`: its settings name `tls: byo` beside `await_secrets`
  (no `install.yaml.given`), which they refuse otherwise, and the install refuses an export
  without a certificate, naming `--cert`/`--key`. That SSH is pinned: the seed gives the
  VM a one-time host key in its cloud-config and refuses any other, as a first contact taking
  whatever key answers would hand the secrets to whoever answered first. The key is a secret of
  little worth: it is served only until the install (from `/run`, so not past a reboot), then
  marked retired on the OEM partition, which a reset keeps and the recovery system mounts too, so
  no later boot serves it, and the VM's own key, read through it (`vm host-key`), is what the
  operator keeps;
  anyone reading the seed or the metadata service later finds a key no system of the VM offers.
  A handoff kit (`internal/kit`) seals a `Given` with a code rather than to an age public key: age has
  no sender authentication, so anyone could forge a kit to a public key, and a kit sets what an install
  trusts (CAs, URLs); age refuses a scrypt file with any other recipient, so a file made without the
  code does not open. The most scrypt work a kit may ask is what Stowage seals with, as it is paid
  before the code is known. `vm kit` takes a kit for a VM that runs, from the operator's machine over an
  SSH link pinned to the key `--known-hosts-line` gives: `take` opens the kit here (a step copying
  the sealed kit and asking the code on the VM would protect nothing more for a second way to fail) and
  sends a `Given` to the VM's `install --given -`, and `create` runs the VM's `kit create --json`,
  whose request (answers included) travels on standard input and whose kit and code come back on
  standard output, so neither the code nor a secret answer reaches the VM's disk, process list or
  journal, and the kit lands where the operator hands it on. `kit check`'s statuses keep their
  meaning across the link, ssh's own failure (255) read as no answer, never as not proven.
  `kit create --json` is on every shape, not only the VM's, so a program (the OpenTofu provider)
  issues a kit on any shape with the code never touching a file it did not choose; its request may
  come from `--request FILE`, as a program running the installer on a Docker host already uses
  standard input for the files a run needs (a mirror's CA, a login). `describe` lists the handoffs
  so that program builds the request and tells a kit's keys from its own without the spec.
  A handoff's `run` and `check` are one-shot containers shaped as the provision hook, not a service
  plus `exec`: Kubernetes has no `exec` verb and no service-pod contract, and the hook already runs on
  every shape. Their output is the hook's `KEY=VALUE` grammar, so on Kubernetes values stay out of pod
  logs through the same record step, in a Secret of their own read then deleted; a file input or an
  `as_file` secret their `env` lists is mounted as the hook's, by key, so the step that must read one
  (to issue a credential from it) never holds it in its environment; a check's Job records
  its exit status there, since `podFailure` could not tell "not proven" from a failed Job. Stowage keeps
  no ledger: single use is the project's script's. `gives` keys are the target's input names with no
  renaming, and lint checks the issuer's side alone, as it cannot see the target's spec.
  A new VM's secret inputs and `byo` material take that channel too (`Given`, `install --given`):
  `await_secrets` keeps its name, and `install.yaml.given`, beside the settings, tells this wait
  from the wait for `--secrets`: a disk of an older release decodes the seed strictly before it
  switches OS, so a new settings key would stop that boot, and without the mark a Given would meet
  the wait for restored secrets and generate new ones. The mark also keeps a VM made for `byo` in
  that mode, as the settings refuse `tls: byo` but beside an awaited secrets export. The TLS checks read a Given's PEM by a name
  of its own in place of a path, so one set of rules judges both. The material is written to a 0600
  file before the VM exists rather than only on failure, so no wait or interrupt strands a VM
  waiting for it; the operator's own files already hold it on that machine. `vm create` waits for
  the release's OS when its disk carries another, as what is sent to the OS it leaves dies in the
  reboot. After the first version (TODO): sealed secrets opt-in per deployment (a SOPS file, the sops library, encrypted to the
  operator's key plus a per-deployment key that alone reaches the target, decrypted at each start
  or boot); then the VM's key sealed by its TPM or released by a KMS, with the same boot flow.
- **Installer** — one installer image for all three shapes. It carries a Go binary with a terminal
  UI built on Charm's components (huh, bubbles, lipgloss), not a shell script with `read` prompts;
  answers files, flags and environment variables make every run reproducible without a TTY.
- **Provision hook** — Stowage runs the container itself rather than a project compose service,
  so the confinement is Stowage's; the hook mints and returns what is app-specific (passwords per
  role), Stowage records it. Correcting an input only the hook reads is `provision --set`; one the
  stack reads is a re-run with `--set`. A value the hook returned that has stopped being true (a
  credential the app's users revoked, data restored from elsewhere) is replaced the same way,
  before the hook runs, so a hook that refuses it can name the command that unblocks it — Stowage
  never edits a recorded value by inference. A value the hook never returned is set the same way
  when its `returns` declares the key: a hook that finds an account it did not create (a database
  restored or shared from another install, a value the operator made it forget) cannot sign in
  with a credential it never had and must not mint one for an account that exists, so the
  operator gives it, and the hook's error names a command the installer accepts. `returns` only
  widens what `--set` takes; it does not bound what the hook returns, and a key the install
  records (an input, a secret, a safe default, a route's domain) is refused, as `--set` never
  changes one through the hook's record. The hook declares the keys it receives (`env`): with
  every value it could read the stack's root secrets from an image that is not the stack's.
  On Kubernetes the hook is Stowage's Job, not a helm hook of the chart: a helm hook cannot hand
  values back (so it would sign in with install-time passwords forever), and its failure under
  `--atomic` would roll back an upgrade for a reason that is not the release's. The Job's record
  step is the release's own installer image (already published per release, found by the signed
  release manifest), so no third-party image or client is involved, and the hook's stdout never
  reaches a pod log, which cluster log collectors ship.
- **Reconfigure is the re-run, not a verb** — the reference has none (a re-run of its installer
  finishes setup; its VM re-renders the cloud-config and reboots), so the first version keeps that
  shape and lets the re-run change what it is given: inputs (`--set`, `--answers`, `--domains`) and
  the front's ports, which matter most on Docker, often run on a workstation where a port is
  taken. The environment is not read on a re-run, so a lingering export never changes an install
  unseen; the changes are logged, not confirmed, so the same run works over SSH and in scripts.
  Only a port the install does not hold is probed. An input that took its default naming another
  (`${KEY}`) is recorded as such (`STOWAGE_DERIVED`): a value derived, never chosen, follows what it
  derives from, while one given once is the operator's and never recomputed. A Kubernetes release records the
  same list in an annotation of its Secret (`stowage.dev/derived`); on one without it, a value equal to
  its default's expansion, as the running release or the new one words it, reads as derived. A run that
  decides no input (`k8s secrets rotate`) does not know the list and puts back the Secret's: not
  known and empty are two values of its type. An export leaves out a derived value only when the
  release's own default gives it again. A Docker or VM re-run and `k8s upgrade` change a recorded input by the same two functions (`takeGiven`,
  `rederive`). `.env.prev` keeps the `.env` a change replaced
  (not overwritten by a second try before a change comes up; an upgrade or a rollback removes
  it), as a secret input's old value is logged
  redacted and going back needs it. A plain re-run never reads the `byo`
  certificate, so its expiry never stops a VM's boot. The generated secrets are never generated
  again, and the TLS mode, its certificate, the loopback address, the registry and the channel
  stay the first install's (a new install changes them). On the VM the settings file is read by
  the first install only, so a change made over SSH survives every boot.
- **No front is a front left out** — a stack with nothing to serve over HTTP (a daemon reached on
  its own ports) declares no `front`, rather than a front with no route: the installer then asks,
  probes and records nothing a front needs (no TLS mode, no 80/443, no route URL), and refuses the
  flags that would set one rather than ignore them. The front's compose file stays, as it also
  carries the L4 ports and the host API, and the Caddyfile is a comment, so the stack's files
  are the same set with or without a front and an upgrade or a rollback copies them as they
  are. No front image is built, pulled or preloaded, and nothing reads the front's recorded
  image to tell how the install reaches its images: every recorded reference says it. A release with a
  front and one without do not upgrade into each other: what a front records has nowhere to go,
  and what it would need was never asked.
- **What Compose renders into a container is labelled** — Compose makes a service again when its
  definition changes, and inline `configs:` content or an environment-sourced secret is copied
  into the container as it is made but is not part of that definition. Before each start the
  installer reads the stack as Compose runs it (`compose config`) and labels each service with a
  digest of what it would render into it, in a stack file of its own: a change then recreates
  that service alone, with nothing to compare by hand. The digest is an HMAC under a key of the
  install's own, kept private beside it: a plain digest of a secret, in a label any `docker
  inspect` shows, would let a weak one be guessed offline. An install without the file (an
  earlier Stowage's) is started without it, so an upgrade's commands before its first start work.
  The file is a stack file: written empty with a new compose file (kept with the same one, so
  a service started before the next start keeps its label), restored with the other stack files, as its labels name its compose file's services and Compose refuses labels of a service
  it does not have.
- **A volume's uid is applied to the volume the stack makes** — Docker makes a volume owned by
  the image's directory it mounts on, root when there is none, so a non-root service cannot write
  a path its image lacks. The installer gives a declared volume its `uid` as the start that makes
  it runs: after the containers are made (the new volume then holds what the image copied into
  it), before they start, recursively, only when its root belongs to another user (Kubernetes'
  `OnRootMismatch`). A volume that exists is never re-owned: its owner is its data's, and a `uid`
  written wrong, or before this applied it, must not rewrite a running database's files at an
  upgrade; an `external` volume is not the stack's. Only the user changes; a group is the
  image's, and a symbolic link is changed itself. The volumes a start is about to make are
  written down first and struck off once they have their uid: a start cut off in between would
  otherwise leave a volume that now exists, and so would never be given it. A listed volume waits
  while no service mounts it (it gathers no data), and is struck off when one mounts it with no
  uid owed (its data is then its own) or when it is gone.
- **The volume helper is an image of its own** — the chown runs as root in a busybox image built
  by `ship` from a recipe in `stowage`, like the backup runner, and published only for a release
  that needs it. The front's image could run it, but would tie volume ownership to the front's
  recipe and ship a Caddy with a project that has no front.
- **Network tuning is a share of RAM, never below the kernel's default, two profiles of rules, applied only where the OS is Stowage's** —
  the stacks scale on connections, UDP (QUIC through the L4 routes) and tunnels, which the
  kernel's defaults starve (socket buffers below what QUIC asks, forwarded UDP unbatched, a
  1500 MTU bridge on a 1460 or 9001 link). A fixed value is wrong for a 1 GiB VM or a 64 GiB
  host, so each memory ceiling is a share of RAM, and every ceiling is memory used under load,
  never held (the one reserve, `min_free_kbytes`, at most 0.5 %). Tuning for the network only
  raises: every memory value is at least what the kernel computes for that RAM (the socket
  budgets its own formula scaled, the conntrack table and `min_free_kbytes` floored at its
  sizes), written as a floor even before the module that brings it is loaded.
  Not every stack is a network appliance, so tuning is not forced: a profile is a list of rules
  in `internal/tune`, and `default` holds only what makes Docker's own path as fast as the
  host's network — a container running as it would on the host (its namespace at the host's
  values, which a new namespace otherwise takes at the kernel's defaults; its open files at the
  host's `fs.nr_open`; its networks at the host route's MTU) and the host parts that path goes
  through (the NAT's connection table, the forwarding backlog, forwarded UDP batched). `network`
  is `default` and the rest: larger buffers and budgets, BBR and `fq`, the ports (`tcp_tw_reuse`,
  a wide local range with the stack's own ports reserved in it, so an outgoing connection never
  takes a port an L4 route or the front publishes) and neighbours of many connections, softirq
  budget, NIC rings, interrupts and flow steering, the CPUs at full speed, the default log
  driver's rotation (json-file's own options, so a service's logging options keep working) — which
  a Kairos VM keeps on every profile, its logs sharing its disk. The
  container's part is per stack, in `stowage-content.yaml`, not in the engine's file: the
  author's profile then needs nothing of the operator, an MTU set on the network the stack makes
  follows the host at each start (written always, 1500 included, so the daemon's own default
  never stands in for it; its driver option judged, and a changed one made again, as a network's
  MTU is set when it is made; a route that does not read that moment keeps the last start's MTU
  rather than stop the stack twice), and the open files' hard limit is capped at 1048576 and at
  the host engine's own hard limit (above it, runc's setrlimit fails where the engine may not
  raise it, as in an unprivileged LXC container), their soft limit at 65536 (a larger one slows
  programs that walk every descriptor; one that needs more raises it). The same file gives the
  front the `logging:` every service of the stack sets alike, read from the rendered model, rather
  than a spec key naming a driver: the compose file already says where the stack logs (a shared
  `x-` anchor is how a stack says it once), a key would be a second place to say it, and the
  rendered model is exact (variables, `extends`, profiles) on Docker and the VM alike. Services
  that differ leave the front on the daemon's default, which `lint` says. The project's author knows the
  load and picks the profile (`tune.profile`); the operator may know better for one host and
  overrides it (`--tune-profile`, recorded, `release` to follow the release again), without a
  new release. A VM raised to `network` is tuned at once, as its boot does; lowered, it keeps the
  higher values until the next reboot, as the VM never records what the kernel held before (its
  boot computes it all again). A Docker host's `tune` judges the higher of the stack's profile and
  the last apply's, as the host's settings serve every stack on it. Interrupts are spread only
  when all of a NIC's land on the same CPUs: a driver's own spread (virtio pairs a queue's
  interrupts) and `irqbalance` are kept. The VM sets interrupts and the governor at each boot; a
  Docker host keeps them until its reboot, as no file of the OS's sets them. A ring resize resets
  the link, so only a link not yet up is resized — the VM's first pass, before its network;
  nothing persistent re-runs it. `internal/tune` holds the rules and is the only place that
  sizes them: the Docker host's `tune` reports, prints or applies them, the containers get
  theirs in `stowage-content.yaml`. A Docker host's OS is the operator's: nothing changes there
  unless asked, Docker is never restarted unasked (it restarts the containers), a ceiling the
  host holds higher is kept, and `--revert` puts back what the first apply found — and a
  ceiling is judged against that record, so a host that shrank is not held at a larger one's
  values (a record from before the profiles names `shared`, read as `default`). RAM is read to
  64 MiB, so a kernel's few KiB never make another host, and the network profile's buffer is a
  power of two, so only a doubling of RAM rewrites the containers' settings and recreates them;
  a start whose engine does not answer fails rather than drop them for one start (which would
  recreate every service twice). What `--apply` cannot change (the NIC's driver, a missing
  `ethtool`, a key dockerd takes as a flag, an interrupt the kernel manages) is advice, n/a or a
  note, never drift, so `--check` settles after an apply. A container's settings are given per
  service — only those its kernel has (a missing key would fail its start: none before Linux
  4.15, nor in a user namespace of the containers' own), and never a service's own. The files
  are named for Stowage, not a stack: two stacks on one host write the same values instead of
  competing. A Kairos VM is Stowage's own and takes its stack's profile at each boot, before
  networkd, and again once the network is up and before Docker (only then are the MTU and a late
  NIC known): from the values the kernel computed for this boot's RAM, with no `sysctl.d` file
  and no state (`/etc` is the boot's), so a resized VM is retuned and nothing stale survives an
  upgrade; its `tune` only reports. Kairos's own boot stage would set a fixed receive buffer
  ceiling after both passes, and its stages give no ordering a later unit can wait for: the
  image drops that line from Kairos's file, and its build fails when the line moves. The
  hypervisor's part is the VM modules' (a virtio queue per vCPU, gVNIC, accelerated
  networking), and the image carries the drivers they need, the two cloud NICs' copied from the
  extra modules rather than its 110 MB. A VM's disk is the app's space plus Kairos's: the state
  partition holds three systems (active, passive, an upgrade's transition), sized from the bundle
  with a quarter more for later releases, where auroraboot's default (three times the recovery
  partition, itself twice the image) left a large bundle's persistent partition next to nothing;
  the bundle records its size, each disk what Kairos takes, and `vm create` adds it to the app's
  declared space, so `size.disk` and `--disk` mean what the app gets. What a stack asks of its
  host (`host`) is one block for every shape, in the platform's own terms, each entry with its
  reason: Stowage writes it only where it owns the host (the OS bundle), and elsewhere `tune`
  judges it as advice and `k8s tune` prints it for the nodes, since a Docker host's or a node's
  kernel and packages are its operator's. The bundle starts from kairos-init's package list, the
  same on every Debian-family image whatever the machine is for, and purges what an appliance does
  without (a listener such as rpcbind's, LLDP's announcements, a vendor's reporting, storage stacks
  it never mounts): no minimal profile exists upstream, and owning the whole list instead
  (`--skip-step installPackages`) would break at each Kairos release. The purge runs before the
  init stage, so the initrd it builds carries none of it, except what that stage needs (dracut's
  multipath module) or enables unconditionally (fail2ban, purged after it). What a release changes
  comes last: the init stage skips kairos-init's `kairosRelease` step (the version reaches only
  `/etc/kairos-release`, never the initrd) and runs with the install stage's fixed version, and a
  last kairos-init run with every other step skipped writes the release's, before the preloaded
  images and `<short>-stow` are copied. The init stage (minutes: dracut, the kernel modules
  reinstalled) is then the same from one release to the next, which the build cache can serve
  under `STOWAGE_RECIPE_CACHE=day`; writing `/etc/kairos-release` ourselves instead would copy
  kairos-init's format, which its own step keeps. Projects cannot share it: the initrd carries the
  project's files (its modprobe, modules-load, initrd network and fsck drop-ins), named after it. A project's packages
  (`host.packages`) come after the init stage, which strips kernel modules. Ubuntu alone: the
  newest kernel (7.0 on 26.04) with long security support; Debian 13 ships 6.12 (a newer one only
  from backports), the RHEL and SUSE families need another package manager and translated names,
  Alpine runs OpenRC, Fedora's lifecycle is short, and Hadron (musl, no package manager, no SBOM)
  would leave `audit` blind on the OS; its system extensions, built with its musl toolchain, only
  move what would still be Stowage's builds from source (the container runtime, nftables)
  outside the bundle. Kernel arguments go into the image's own boot script, not
  Kairos's shared GRUB environment (`extra_cmdline`): each system boots with its release's, so a
  release whose arguments fail to boot falls back to the passive system with its own, a rollback
  takes its own back, and the recovery system boots without any. The CPUs' frequency is a posture
  of the stack (`host.power`), not of the network profile: a latency-bound stack wants it on any
  profile, and a throughput one may not want its power. PM QoS (`/dev/cpu_dma_latency`, held
  open) is left out: it needs a process holding it for the host's life, and the C-state cap it
  stands for is a kernel argument. `tune` names `power-profiles-daemon` and `tuned` rather than
  masking them: on a Docker host they are the operator's, and the VM has neither. The modules a project declares (`host.modules`)
  are files of the image's `/usr/lib/modprobe.d` and `modules-load.d`, not a boot stage: they
  hold from the initramfs on, before a driver binds, and `/etc` is Kairos's persistent state,
  which every boot fills from the image without deleting (a file a newer image dropped would
  outlive it, and reach an older one on a rollback). The build proves modprobe and systemd read
  them; `tune` reports the running kernel against them and sets nothing. Firmware
  (`host.firmware`) is a file the build checks, not a package: the bundle already carries the
  distribution's firmware, so a project names what its hardware loads (an E810's DDP package)
  and the build proves it there, rather than a driver of one NIC being Stowage's special case.
  Left out: Docker's userland proxy (turning it off breaks
  a loopback install on `::1`, and it carries only local traffic), host networking (the stack's
  isolation), the NICs' offloads beyond forwarded UDP (a driver's defaults are its best).
  On Kubernetes the node is the cluster admin's, so the installer never touches it and reads
  no `tune.profile`: no privileged pod, no DaemonSet. The node is tuned by the same `tune`, run
  on it, and the pods get only the network profile's namespaced settings whose namespace
  default is fixed, so no node's size enters them. They are the same on every node, and the
  chart takes them as one value. The TCP buffer sizes come from the node (a pod's namespace
  copies them), and so does the SYN queue, sized from the node's memory, which the installer
  cannot read. A cluster-wide read would be a grant an operator limited to a namespace lacks,
  and the smallest node is no bound for the others. The kubelet calls those settings unsafe and
  refuses a pod with one it does not allow, so they are the operator's choice
  (`--unsafe-sysctls`), and `k8s tune` prints the kubelet's setting. A report pod is left out:
  unprivileged, it reads only its own namespace, and reading the node's needs `hostNetwork`,
  which the baseline Pod Security level refuses. The values are written at install time, as
  the release's `stowage` block is written at ship before any cluster is known.
- **Bare metal is Kairos's installer, not a disk written by hand** (`iso`, `vm create
  --platform metal`): AuroraBoot's `build-iso` of the same bundle, the machine's seed the ISO's
  own `/config.yaml`, which Kairos's installer reads for an automated install, so a server gets
  the VM's boot, A/B upgrades and health gate unchanged. One file per machine, one medium: a BMC's
  virtual media or a provider's console takes one ISO, and nothing pairs two sticks. The seed is
  written in place, not by remaking the ISO (xorriso's `-boot_image any replay`, which needs a
  container on the operator's machine and in an OpenTofu run): the ISO is published with its
  `/config.yaml` padded with comment lines to a fixed size (1 MiB, under the 2 MiB past which
  Kairos's collector skips a file; auroraboot copies the file as it is, a template only of `[[[`
  delimiters), recorded on the disk (`dev.stowage.disk.seed-bytes`), and `vm create` writes the
  machine's cloud-config over those bytes, padded the same way: libisofs writes a file as one
  extent that the ISO 9660 (Rock Ridge) and Joliet trees share, which `ship` checks before it
  publishes the ISO (another auroraboot fails the ship, not every machine's download) and the
  writer again, and nothing at boot checks the ISO's bytes. The digest is the registry's ISO's, checked before the
  write; the file then is the machine's, holding its host key. The raw disk written with `dd` works too, but needs a live
  system to write a server's internal disk from. What is Stowage's: the ISO embeds the raw disk's
  state partition (Kairos's installer sizes it to the images it writes, leaving a later release
  no room) and the screen's console last (`grub_options.extra_cmdline`, which every entry reads,
  the recovery one included: a server has a screen, a VM a serial port); the disk is named
  (`--device`), as Kairos's `auto` takes the largest disk, which may be a data disk; the machine
  powers off rather than reboots, so the installer stick cannot boot again and wipe it. The
  seed carries the ISO config's two settings (the state partition, the console), as it replaces
  it. The installer copies the cloud-config it ran with to the installed system (`90_custom.yaml`,
  re-serialised: the padding goes): the seed's `after-install-chroot` stage (the one that sees
  the installed system's OEM partition as `/oem`) moves the copy to `95_userdata/userdata.yaml`, which Kairos's datasource stage takes for the first boot's pull, so the stages
  run once a boot and no boot pulls the seed again, as on a VM. The live system boots the
  bundle: its units, its SSH and the seed's stages skip live mode (`/run/cos/live_mode`, the
  guard Kairos's own stages use), so the installer is no host of the stack and its host key is
  never the one `vm create` learns. Left out: Redfish (AuroraBoot has it, a server room's tooling
  decides), Trusted Boot (UKI, a boot chain of its own), and TPM-sealed encryption (TODO).
- **One platform per delivery, a netboot among them** (`netboot`, `vm create --platform
  metal-ipxe`): how the seed reaches a server decides the files, so each delivery is a platform
  (its formats and steps), never a second flag. A netboot is iPXE, which nearly every bare-metal
  provider and server room runs, so no provider is integrated: Stowage writes files, an OpenTofu
  root of the operator's (the provider's own resource) boots the server. The `netboot` disk is
  the installer ISO's kernel, initrd and root filesystem (AuroraBoot's `netboot`), one tar as one
  layer, so the registry, the mirror and the signatures treat it as any disk. The boot script is
  Stowage's, not AuroraBoot's (`install-mode-interactive`, `ip=dhcp`): `install-mode` and the seed
  as `kairos.config_url`, whose install block gives what the ISO's embedded config gives (the
  state partition, recorded on every disk as `dev.stowage.disk.state-mib`, and the screen's console)
  and reboots rather than powers off (no medium to take out; the provider's persistent netboot is
  the operator's to turn off). Its files come over https alone: the installer's root and the seed
  would otherwise be anyone's on the path; the seed's URL carries a random token, as it may hold
  the one-time host key until the operator removes it. `vm seed --disk-only` is the disk set alone,
  for a program checking a VM can be made again: a seed needs the machine (metal's `--device`),
  that question does not. A private CA (a site's mirror) reaches the installer as
  iPXE places a named initrd at its path (the initrd's trust store, which reads `--base-url`
  alone), then through the seed's `rootfs` stage, which immucore runs in the initrd before the
  chrooted `initramfs` stage and the agent's install read the seed again in the installer's root.
  `--network boot` is for providers that give the address in iPXE alone (no DHCP): iPXE's settings
  of the booting NIC become dracut's `ip=`, and the installer renders them after the install, with
  the release's own `<short>-stow` (the live root is the bundle), as the static network `--network
  static` writes, into an `/oem` cloud-config, rendered by the code that renders every other
  network. A seed stays one machine's (its host name, its one-time host key, which the first
  install's SSH is pinned to). A private CA replaces the initrd's trust store rather than adding
  to it (iPXE places a file, it merges none), so with `--registry-ca` the site serves the files
  with a certificate of that CA.
- **A stack between networks names its interfaces by role** (`host.interfaces`), in the
  platform's own terms — networkd's `[RoutingPolicyRule]` and `[Route]` settings, ethtool's —
  rather than a model of Stowage's: an appliance's routing (a TPROXY's mark to a local table)
  and its NICs' tuning are the project's, and the keys say what networkd and ethtool say. The role
  is the interface's name: one udev `.link` file a NIC, by its MAC, written in the seed's
  initramfs stage so the booted system's udev names it, and renamed at the first boot when it was
  named before; the firewall's `iifname`, the routing's drop-ins and `tune` then name the role,
  whatever the hardware calls it. A VM of one such NIC needs no MAC (its original name is
  matched, then pinned to its MAC by the first boot, below): a cloud, whose NICs' MACs are its
  own, takes one; a hypervisor's several are generated (random, written once into the seed and
  printed for the root: two VMs of one host name never share one), a server's are always given (it may have more ports than the release names). A VM
  keeps its NICs as its cloud-config named them: the override matches what the seed's own file
  matches, never a guess from the running release (that file not reading refuses `network set`
  of the primary, and at boot leaves the override an earlier boot rendered as it is, said on the
  log and the banner: dropping it or matching every NIC would each change the network on a
  guess); a port on a role no NIC is named for fails
  closed (warned), as opening it on the other interfaces is what the role was declared against.
  An optional role is a NIC some sites have and others do not: its absence is the machine's shape,
  not drift, so it is neither reported nor warned, and `vm create` makes it only on demand — a
  cloud's one-NIC VM then takes the release. Of more than one NIC role, the kernel's ARP defaults
  (any NIC answers for any address of the host) let a client on an L2 two roles share reach a
  role's address through another NIC, past its per-interface rules: `arp_ignore=1` and
  `arp_announce=2` are set on `all` alone, as the kernel takes the larger of `all`'s and a NIC's,
  so one attached later is covered without a per-NIC key that would need the NIC present; a
  project's own `all` value is its decision, and a NIC's or `default`'s value below `all`'s is refused at lint
  rather than overridden in silence (the kernel takes the larger), naming the `all` key to set. The VM alone: a Docker host's ARP is its operator's (an address on
  `lo`, a VIP, answers on any NIC there by design).
  A NIC a later release names is attached (on its platform, then `network attach`) rather than the VM made
  again, which would lose its data: the seed is pulled once, at the first boot, so the NIC is
  recorded on the VM and written as a cloud-config of its own on the OEM partition, which every boot
  runs after the seed's — its `.link` in the initramfs stage too, so udev names it from the start.
  A seed's MAC-less link (one NIC role) would let a NIC added later take the role's name, so the
  pin is made at the source, where it is certain: the VM's first boot, the one moment the VM has
  that NIC alone, pins it to its MAC and its own driver (the seed's own 10- `.link` replaced by
  one matching both, so the role has one `.link` and the original-name match is gone — a 09- file ahead of it
  would leave that match for any NIC the pinned one is not; written at every boot by a
  cloud-config of its own on the OEM partition, which a reset keeps, sorting after the seed's,
  whose step writing the file skips once the pin reads whole, so neither yip's order nor a race
  between the two decides the file), and only when exactly one free NIC is there
  and it holds the role's name — never a guess later, when the order the platform and `network
  attach` ran in could hand the name to the wrong NIC. A free NIC is one no attached role's
  `.link` names by its MAC (another role's NIC is never taken, whatever order the boots and
  attaches came in) and not a virtual function beside its NIC (below). Generating a MAC for the
  one NIC instead would break a VM made by hand (no platform step passes it) and a root that
  seeds again (a new MAC strips the installed NIC's name); the pin needs neither, and serves a
  cloud alike, whose MAC is known only once the NIC exists. A NIC replaced on the platform loses
  the pin's match: a boot finding no NIC that the pin's MAC and `Driver=` value match, as udev
  matches them, and exactly one free NIC pins that one and names it the role at once (as the
  seed's rename does: the `.link` file, written before udev ran, no longer matched it) — one NIC
  is as certain as the first boot; with none or several it guesses nothing and says so. The pin
  is read by one parser, which accepts only a `Driver=` value the pin writes and the pin's
  cloud-config whole; anything else is no pin, written again.
  An accelerated networking's virtual function (Azure's: `mlx4_en`, `mlx5_core`, `mana`) has its
  NIC's MAC. A driver list cannot tell it from a physical NIC of the same driver (a Mellanox
  server's), so the NIC count leaves out a NIC another enslaves (`/sys/class/net/<nic>/master`,
  in Go and in the boot's shell alike): hv_netvsc enslaves its virtual function as the VF
  registers, before udev renames it (the kernel's `netvsc_vf_join`, from the `NETDEV_REGISTER`
  notifier; Microsoft's dmesg shows `joined to eth0` before `renamed from eth1`), and by the
  boot stage that counts, udev has settled; one not enslaved yet, of those drivers and of the MAC
  of a NIC of another driver, is left out too. One rule gives the `Driver=` value of a `.link` by
  MAC, the pin's and `network attach`'s alike, from the NIC's driver (`ID_NET_DRIVER`, the very
  value `Driver=` matches — `mlx4_en`, not the PCI device's `mlx4_core`): a virtual function's
  driver is matched itself (that NIC is a physical one of it: leaving them out would never name
  it); any other, or none known, leaves the virtual functions' drivers out. Matching any other
  driver exactly would lose the NIC at a change of its model keeping its MAC (virtio_net to
  e1000); leaving the virtual functions out is all a match by MAC needs to never name one. The
  original-name match, which cannot know the NIC's driver, leaves them out too. A `.link` by a
  MAC the seed is given (several roles) matches that MAC alone. `network attach`, which runs on
  the VM, reads the NIC's driver as the pin does (`ID_NET_DRIVER` of the NIC's ifindex, in Go and
  in the boot's shell) when the NIC is there — of several NICs of the MAC, the one whose driver
  is not a virtual function's, else refused, as which one is the NIC is not known — and records
  it in `interfaces.yaml`; with the NIC not there yet it records none — a physical NIC of those
  drivers attached before it exists is named only once a run again with it there records its
  driver. A run again keeps the recorded driver for the same MAC while the NIC is absent: the
  record is the only place it survives. Two attaches at once would each write the record whole
  from what it read, so one would drop the other's NIC: they take a lock in the install
  directory. The hint for a role recorded and there says it is named from the next boot only when
  the link as written matches the NIC's driver, and names the run that rewrites it otherwise.
  The primary's override, while the cloud-config's network does not read, cannot be rendered
  (which NIC it matches is not known, and matching every NIC is never right): the boot leaves the
  file an earlier boot rendered, and the daemon's start leaves it too; a change awaiting
  confirmation then is undone by removing its file — the settings before it cannot be rendered,
  and keeping a change never confirmed is the one outcome a window exists to prevent — so the
  cloud-config's settings apply, and the banner and `network` say so.
  A VM seeded before the pin (0.40.0) is not migrated: no code reaches its seed, so its NIC is
  pinned by hand (a cloud-config on the OEM partition, documented in vm.md), and a record of
  0.39.0's `network attach` pins (`pin: true`) is refused naming that fix, rather than read.
  The platform's NIC goes through the module's state, index 0 untouched, and
  TrueNAS's power step restarts the VM, as a device applies at a start; the other platforms' are
  attached by hand until one is asked for. The routing and MTU are
  the image's drop-ins (the release's, so each system boots with its own), the addressing the
  seed's (the install's). A secondary NIC never takes the default route, the DNS servers or the
  host's name: the primary's addressing is the machine's network. A tun device is the service's:
  only matched by name and given its routes, its addresses kept. On a Docker host or a node the
  NICs are the operator's: `tune` advises, `k8s tune` prints, nothing is written. Left out: bonds
  and VLANs (networkd has them; no project asks), several NICs on a cloud (TODO).
- **What a service asks of the host is one entry** (`services.<name>`): its memory share (moved
  from `stack.memory`; a percent of the host's RAM, with a `min` — the least the service needs,
  which a small percent of the least VM would not give: lint computes each share on
  `size.min` and warns one under 128 MiB stating none — and a `max`; the compose file's own limit
  stays a floor too), its whole cores, its nftables table, its address of its own. Cores are
  allocated, not named: a release cannot know a host's CPU ids, so the install gives whole cores
  from the top, a core's threads together, never CPU 0's (the host's timers and default interrupts),
  the same on every start and boot, and `tune` computes the same sets for the NICs' steering, with
  no state between them. A service's cores are a count or a share in the memory share's form
  (`{percent, min, max}`), computed at each start on the cores beside CPU 0's — the ones a service
  may take, so shares summing to 100 % fit without their floors — rounded down, never over the
  percent asked, `min` (1 unset) winning: a release sized for its least VM and a large server is
  one value. One rule (`spec.Cores.Resolve`) serves the start, the upgrade's check, `tune` and
  lint, which computes each share on `size.min` and `size.recommended` as the install would. A
  count stays a number in the payload's JSON, so a release's digest does not change with the form.
  Left out: the NICs' NUMA node choosing a service's cores (no multi-socket host asks yet), and a
  software mirror of the OS disk (Kairos installs on one device and its partition discovery does
  not read md arrays, kairos-io/kairos#3870): a server's mirror is its controller's RAID volume. An interrupt is judged where it runs,
  its effective affinity, but the kernel moves an MSI interrupt only when it next fires: one that
  never fired (a virtio NIC's config interrupt) would keep its old CPUs for good, so when those lie
  outside the affinity asked it is judged by the one asked. One that fires is judged by its
  effective CPUs even outside the ones asked: the kernel may place a vector elsewhere for good (no
  vector free there), which is the drift `--check` exists to show. Whether a NIC's interrupts are
  stacked is where they run now. A service's nftables table is a file of one `table inet <service>`, which
  the VM replaces whole in one transaction (no doubled rule, no gap) when it is absent or changed,
  leaving the sets a service fed otherwise, a changed one recreating its service so it feeds them
  again, and deletes once the release drops it; the host's own table stays Stowage's, and the app socket feeds only
  a declared set of a declared table, its elements checked before nft runs. A table of two
  postures (a default-deny floor, an observe mode that counts and accepts) is one release: an
  input picks the file, each posture a whole table file judged as one, rather than a template
  Stowage would render (the general form, a table its image generates, stays deferred). Every
  file declares the same sets, so the sets route and the inputs that fill them are the table's,
  whichever posture is loaded; the value is checked where the input is given and again at the
  start, which loads nothing on a value without a file. A load leaves the conntrack entries of
  the connections open before, which a table's established fast path and its nat rules never judge
  again, so a posture's switch would enforce on new connections alone: `flush_conntrack` flushes
  the host's whole connection-tracking table after a load anew, an opt-in because the flush also
  cuts the host's and the containers' outward connections whose replies the VM's input chain then
  drops, and a host firewall's reload (firewalld, ufw, nft) flushes nothing either. No narrower
  set is generic: a table may judge any packet the host sees, and marking the entries it judged
  would rewrite the project's rules. The flush goes through netlink (no `conntrack` tool in the
  bundle), marked before the load so a start cut off before it flushes at the next. A set's
  change is a change of the rules' verdicts like a table's: an element removed from a set the
  rules admit by, or added to one they deny by, leaves flows open that the set no longer admits,
  and Stowage cannot tell which way a set is used, nor which end of a flow the rules read. So a
  change of an input's elements, at a start or through the app socket, ends the flows of every
  element it changed, added or removed (the set listed before and after: what nft changed, not
  what was asked), matched by the set's key against every address and port of the entry's two
  tuples: a superset of the flows the element judged, each re-judged as new, where a whole-table
  flush at each of the app's calls would cut every flow of the host's. A key type with no tuple
  field to match (an interface, a mark) cannot be narrowed: a start flushes the whole table, as
  it did before narrowing existed, but the app socket keeps the flows and warns, as a flush at
  each of its calls would cut every flow of the host's. A set no
  longer filled, or filled anew, loads or flushes as a load does, and so does a sets record that
  does not read; the same values end nothing. A change nft refuses removes the mark it wrote, and
  the boot drops a mark still due, as a reboot empties the table; a mark an earlier start left
  (its listing before is lost) flushes the whole table. The feeder is often
  not the table's service: a token of the socket is the host's to lose, its `sets` routes deciding who
  the firewall admits, so the least-privilege stack gives it to a service its clients do not face, which `feeds` the proxy's
  table. A feeder carries the fed table's load token in its label, so a load recreates it as it
  does the table's own service: a recreate is the one signal every service already acts on, where
  a journal event would ask each feeder to follow the events and a timer leaves the sets empty
  until it fires. Operator settings held in a set (an allow-list) come from inputs (`sets`),
  written at each start on every shape the table loads on: a Docker host serves no app socket (no
  daemon runs there between starts), so an input is the one feed both shapes share. A set an input
  fills is the input's alone (emptied first), so a re-run's change is the set's whole content. A
  host-network service's ports are accepted from the stack's bridges as a whole, not per client
  container: the containers' addresses are Docker's to give and change on a recreate, so a
  per-source rule would need addresses Stowage does not own; lint warns instead where it matters,
  a front route whose guard the service would then be reached past. The kernel keeps no
  table over a reboot while Docker's restart policy brings the containers back as soon as it
  starts, so a unit ordered before `docker.service` loads again the files the last start loaded
  (on the VM a unit of the OS bundle, as its tuning units are, its files on the persistent
  partition; on a consented Docker host a second unit beside the start's): a service never runs
  a moment without its table. Not `nftables.service` and `/etc/nftables.conf`: the firewall is
  reloaded from that file while the stack runs, and a table reload empties the sets its service
  fed. Each boot load writes a new token, so the boot's start still recreates the services, which
  feed their sets once the host daemon serves. What is left for the start is closed meanwhile: the
  input chain drops by default, and Docker's FORWARD policy drops what the roles forward.
  Cores are checked against the host before an upgrade changes anything, and against the VM's
  least size by lint: on the VM a start that fails for them would follow a written OS, a reboot
  and the health gate's way back. An address of its own
  is an ipvlan (L2) network on the role's NIC, its subnet read from the NIC at each start, because
  a bridge's NAT is what such a service avoids; its traffic crosses no host firewall, so its rules
  are its table's. Kubernetes gets the equivalents as the cluster's: the CPU manager's static
  policy, printed.
- **An upgrade that overlaps is Compose's own scaling, not a proxy** (`services.<name>.update:
  start-first`): an appliance's clients cannot be told to retry, so its new container must serve
  before the old one stops. Compose has no start-first order outside Swarm, so the start scales the
  service to two with `--no-recreate` (the old container kept, the new one made with this start's
  configuration), reads it until it serves, then stops and removes the old one, before the
  stack's own `up`, which then finds the service as it runs it. Stowage holds no port in between:
  two containers cannot publish one port, so a service reached from outside runs on the host's
  network and shares its port the canonical ways, `SO_REUSEPORT` or the app's own socket handoff
  (`update_socket`, a volume both containers mount); one behind the front is reached by name,
  which answers for both. A handoff the old process starts when told to go (`update_signal`)
  cannot wait for the new container's health, which follows the handoff: the old one is signalled
  once the new one runs, and the new one's health read until it decides. Compose's `--wait` is
  never asked, with or without a signal: one judge reads the new container (a decline under a
  restart policy, a restart after the signal), where two would each see a part of it. Running is not ready: a new container still preparing, or failing during it,
  must not have the old one hand its listeners over, so `update_ready` names a file the new one
  writes in the shared directory once it can take them, and the signal waits for it (read with
  `docker cp`, which needs nothing in the image; against what the old container saw before the new
  one started, not against a clock: the engine's start time and a file's are not one clock, and an
  earlier overlap's file must never count). The overlap is the spec's for every
  start, yet a handoff may be sound only while the listeners are unchanged: the new container
  declines it by exiting with `update_decline_status` before the signal, and the start replaces
  the service stop-first rather than failing. Both are the app's word, not a probe Stowage runs. A failed new container is removed and the old one keeps serving: the
  start fails as any other, and the release's rollback is unchanged. The overlap starts only
  against what already runs: a dependency the start makes or changes, an anonymous volume, a
  container not healthy leave the service to the stack's start, stop-first, rather than start the
  new container against the old world. The front tries an unreachable upstream again for 5 s on
  every route, not only a start-first one's: a restart of any service then costs a wait, and a
  down upstream answers 502 after 5 s instead of at once. Compose makes a network whose
  configuration changed again under every container on it, so an overlap runs only on networks
  the last start that came up ran: the digest of each is recorded (`.stowage-networks`), and the
  overlap compares the ones its service joins and the ones the services it depends on join, theirs
  included, as `up --no-deps` starts none of these yet still makes their networks again. Each is
  taken of the model with the installer's own compose file merged in, not of a second rendering.
  The record is read and
  removed as a start begins, before it changes anything (one it cannot remove fails it there),
  put back only when the start fails before it may have moved a network (the overlaps make none;
  the stack's own start and a teardown for a changed MTU or IPv6 can), so a start that fails later
  leaves none and the next replaces its start-first services stop-first. The record is
  for availability alone: a stale one (the engine's networks moved by a run that never reached the
  start, a power loss between writing the stack and starting it) lets an overlap's `up` make the
  diverged network again, stopping what is on it until the stack's start brings it back or the
  start fails, never losing data, so the engine's networks are not compared with it. What the
  overlaps read of the engine is read once for them all: the digests and the images, which no
  overlap changes, then one listing of the containers. An overlap ends that listing, as it replaces
  a container and waits as long as its app takes to be healthy, while a dependency may fail or a
  container may join another's: the next service takes a new one. A container gone since the listing
  is left out and the rest read again; any other error fails the start. Kubernetes has it as a
  Deployment's strategy, which the chart sets.
- **A service down is told, not recovered** — Stowage sets no restart policy of its own: the
  compose file's `restart` is the project's choice, as a restart alone does not recover every
  service (one whose state a crash corrupts), and lint warns a long-running service with none
  (`restart: "no"` says it is meant). What Stowage adds is visibility: `status` and `ps` name a
  service down with its exit code, whether its memory cgroup killed it and its limit (docker
  inspect, as compose ps tells neither), and the VM's host daemon looks every minute after the
  health gate and journals `service.down` when a service becomes down — a stretch is one event,
  a crash loop's included, keyed by service: run identities (a container, the end of its run, a
  restart count Docker resets on a start by hand) each missed a crash in some case. The look is
  a read: it never takes the lifecycle lock, which a verb arriving at the same moment would find
  held, but reads its holder from the kernel's lock table, and a look the lock or a job cuts is
  dropped whole, what the last one saw kept. A policy's restart is no event (`ps --json` shows
  the count). An operator's `stop` that exits non-zero is a service down too, its signal named
  (`exited 143 (SIGTERM)`): Docker records no stop's author, and every way of telling it from a
  crash Stowage could keep (a mark by container, by the end of its run, by its exit code) hides a
  real crash in some case — a start that failed, a run that did not recreate it, an inspect that
  did not answer —, which is worse than naming a stop the operator made. A service exited 0 is not
  down: Compose does not tell a one-shot from a service that stopped of itself, so the exit code
  is the line. Readiness is the compose healthcheck's: the install is done when every service
  runs and every healthcheck passes, so lint warns the long-running services with none rather
  than the install waiting on something it cannot see.
- **Memory follows the host** (`stack.memory`): a service's limit is a share of the RAM, set in
  `stowage-content.yaml` at each start, so a resized VM or host is followed at its next start
  without a new release. A share only raises: the compose file's own limit and its reservation
  are floors, as the kernel's defaults are for the network tuning, and the shares together leave
  at least 10 % of the RAM to the OS, the engine and Stowage's own front and daemon — the floors
  can take a small host past it, which the compose file's own limits asked for anyway. A share's
  `min` is such a floor stated in the spec, the least the service needs: a percent sized for a
  large host is an unusable limit on the least VM (5 % of 2 GiB is 92 MiB), and the compose limit
  would then have to be written for the least host and hold on every other. It wins over `max`
  (lint refuses a `min` over it), and its part of each container is rounded up to the byte, not
  the MiB, so the containers never get less than it states and a `min` equal to the `max` gives
  the max. Lint computes each share on `size.min` with the installer's own arithmetic
  (`spec.Share.Limit`), so its warnings are the limits the VM gets; floors together past the
  shares' 90 % are warned, not refused, as the compose file's own floors are: the limits are
  ceilings, which the kernel enforces only under pressure. A share is
  the service's, split among its containers, so a scaled service takes no more of the RAM. Docker
  Desktop gets none: its containers' RAM is its VM's, which the host does not show. The limit goes on the key the
  compose file uses (Compose refuses `mem_limit` beside a distinct deploy limit), and the swap a
  `memswap_limit` allows is kept. A service learns its size from its environment
  (`STOWAGE_MEM_LIMIT_MB`), not from compose interpolation: the limit depends on the compose
  file's own one, which interpolation would make circular, and a container recreated for a new
  limit reads the new value. RAM is read to 64 MiB, as the network tuning reads it, so a kernel's
  few KiB never recreate a service. The chart is left out: a node's RAM is not the installer's
  to know, and a chart's `resources:` already say what a pod gets.
  A share may take a maximum (`{ percent, max }`), because a service's use stops growing past
  a size of its own and a large host would otherwise hand it RAM no other service gets back; the
  maximum caps the share, not the floors, so the compose file's limit still wins, and a share
  without one renders in the spec's JSON as the bare percent, so its digests are unchanged.
  Lint can only say the percent is never reached where every host is bounded below: a VM's
  `size.min`, not a Docker host of any size.
- **The VM's size is the release's to state** (`shapes.kairos.size`): the project knows what its
  stack needs, the operator the hypervisor, so `vm seed` gives it (`size`: `recommended` the
  default, `min` the least) for a root to default to, refuse under and warn under, and `vm
  create`'s steps state it. It is read where a VM is made, never on it, so it stays out of the OS
  bundle's view (as the disk formats do) and changes the installer alone. A root that sizes by an
  instance type checks it itself: Stowage cannot map an instance type to CPUs and memory.
- **A test release is the project's, overridden at open** (`--test-registry`, `--test-key`,
  `--test-public-key`, `--shapes`): every command that opens the project sees the same release,
  so a test run ships, verifies and promotes without a rewritten spec, and the publish and trust
  code paths are the production ones. What it may not be is the project's release: the
  project's registry (compared as the registry names it) is refused, a signing project's test
  release must carry the run's key, and the run's public key replaces `public_keys` rather than
  joining them — no install of the project ever trusts a test key, and a test release reaching
  the project's registry would fail every install's verification. Its credentials are the run's
  too: the project's push token is never sent to another registry, its pull account never baked
  into an installer published there, and nothing of it reaches a cloud (`cloud_publish`) or the
  project's packages service (`registry.delete`). `hook` refuses the flags: its background ship
  runs without them.
- **Docker's verbs reach the stack through the install's own compose files**: `ps`, `logs`,
  `restart`/`stop`/`start`, `exec` and `uninstall` run `docker compose` with the files a start
  uses, so an operator never needs the project name or labels. The verbs that change the stack
  take the lifecycle lock. `schema`, a health check and `secrets export` only read, hold no lock and
  never make a lifecycle run wait: their containers carry a label with the time their run is over
  by, so what a killed one leaves is found by the engine alone, with no file or lock to agree with,
  and a run that takes the stack down (`uninstall`, `reset-db`, networks made again) removes them
  all, then checks that the networks are gone, as Compose leaves a network in use and exits 0
  (one that has to go is an error, any other a warning: `reset-db` needs no new network, a start
  only the ones it makes again, and an operator's proxy on one is common; `uninstall` needs all
  the stack makes gone, as nothing of the install is left to remove one later). Volumes are deleted
  only after that check, never in the same `down`, which would delete them and then fail. So
  does a start whose networks' record differs or is absent, before Compose makes one again: it
  would stop the stack, then fail on the reader. The record is thus every start's, start-first or not.
  `uninstall` keeps the data unless asked — the volumes and the
  directory together, as a database's volume is useless without the secrets `.env` holds — and
  prints how to bring it back or delete it, as `k8s uninstall` does.
- **`KEY_ACCEPTED` is derived, never chosen**: written from `KEY_NEXT` and `KEY_PREVIOUS` by
  every pass, upgrade and install, since the two are never both set; a compose file or a chart
  reading it alone accepts what both would.
- **The last pass of a rotation asks the project** (`secrets[].finish_check`): Stowage cannot know when
  nothing needs the previous value. For a secret that signs tokens, waiting their lifetime is enough;
  data encrypted with a key stays so until the application encrypts it again, and a `--finish` before
  that loses it. So the release answers, before anything is recorded, where `health` and the provision
  hook run after the value is gone. It is a step shaped as a handoff's `check`, one contract (exit 0,
  2 unknown, any other no), and unknown keeps the value. No flag overrides it: a check that can only
  refuse for ever is the project's bug, and one whose remaining values no key reads answers 0. On
  Kubernetes its Job holds the step's container alone, its exit status read from the pod's: a handoff's
  check records its own in a Secret, as its run does, which takes an account, the installer's image and
  so the registry; `k8s secrets rotate` reads none. It takes the provision Job's name, since a longer
  one could pass a Job's 63 characters with a long release name, and a refusal there would hold the
  rotation for good. Every Job Stowage creates, and its pod,
  carries a label of its run, so a run never reads, nor deletes, the Job another put in its place. With no lock there, the values are read again after it, and a previous value that
  changed meanwhile is not dropped on its answer. A release is run by the installer it carries, which
  reads its own spec, so the key adds no feature to `needs`.
- **The month guard refuses at release time only**: `lint` stays a warning, so a project checks
  and plans across a month's turn, and `ship` and the commit hook — the two ways a release
  starts — refuse; `promote` re-tags a published release, whatever its month.
- **The adoption proof lives in the tree** — Stowage knows no project, so the proof that a
  production project can adopt it is `examples/full` made a working stack with that project's
  traits, walked through each shape's lifecycle by its own end-to-end suite; a real project's
  adoption happens in that project's repository, and what it finds missing comes back here as a
  change to the example and its suite.
- **Upgrade runs the new release's installer** — the old binary never interprets a newer format;
  the installer the install keeps (`<dir>/<short>-stow`) is the one that rolls back, and the
  previous one is kept with the release it carries. A rollback keeps every value but the
  release's own, so a secret an upgrade minted survives a rollback and the next upgrade.
- **Installer executable embedded in `stowage`**, not a base image: `ship` makes each release's
  installer image in process (no Docker build, no base image to pin or mirror), and the Stowage
  version that publishes is the one that installs.
- **Front built by `ship` from a recipe embedded in `stowage`**, not mirrored from Docker Hub nor
  from a Stowage registry: an install pulls nothing but the project registry, the Stowage version
  that publishes chooses the Caddy (as it chooses the installer), and a front with a DNS plugin
  needs a build anyway. Its inputs are the recipe's bytes and the platform, so each project builds
  it once per recipe and every later release re-tags it; the cost is one Caddy build, with
  network access, on the publisher's machine.
- **A release is run by the Stowage that built it** — an installer reads only its own Stowage's
  spec format: a kept installer is identified by its release manifest, its spec read only when it
  loads as this Stowage's; a payload this Stowage refuses is put to that installer itself, which
  reads its own before anything else: read, it is another format; not, it is corrupt and refused
  (no outside rule tells a moved key from damage), and a rollback starts the previous release with its own installer, through a
  verb every installer has (a re-run on Docker, `boot` on the VM). So no installer tolerates or
  migrates another format (no compat until 1.0), an install crosses Stowage versions anyway, and
  the checks keep running wherever the two formats agree; what only a spec of another format
  tells (its dropped inputs, whether it reads a newer schema) is logged as not known, which the
  checks already treat as no proof. The schema baseline is the exception: read alone from the
  spec (§ 6), it is told whichever Stowage wrote it. The barrier check, the current release's
  own, still refuses.
- **No Stowage registry** — every runtime piece is in the `stowage` binary (an executable or a
  recipe `ship` builds into the project registry), so `stowage.lock` pins a version, not digests;
  operators only ever pull from the project registry.
- **A login is shown by one verb, on a terminal** — `secrets show KEY`, not `secrets export KEY`
  narrowed to one key: `export` means a file encrypted to keys kept off the machine, and an
  unencrypted mode of it would make "export" mean two things. It shows only `settable` secrets
  (the ones a person types, which the operator may set anyway), never a database password or a
  key the data was made with; and only when standard output is a terminal, checked before the
  value is read, so a script or a CI log never captures one — a program that needs a value
  reads the install's own record with the rights that record needs. On the VM it is an
  operator-socket route: the group that may use that socket can already run a command in any
  container, so a root-only check there would protect nothing.
- **The front's interfaces are held where Docker's DNAT is judged** — by the original destination
  port of a translated connection (`ct original proto-dst`, `--ctorigdstport`) and the interface it
  came in on, not by publishing the front on each role's address: an address a DHCP lease changes
  would drop the front, a device's name does not change. Nor by running the front on the host's
  network on the VM alone, which would be a second model of the front across shapes. The stack's
  bridges stay allowed (a container dialling a route's address). On a Docker host the rule is the
  consented allow chain's, as the allowlists are, and IPv4's alone where Docker's userland proxy
  could carry IPv6 clients past it.
- **A secret delivered as a file is the file-input mechanism, opted in per key** (`as_file`), not
  compose's own `secrets:` with a `file:` source: outside Swarm that is a bind mount whose `uid`,
  `gid` and `mode` are ignored, so the file's mode is set on the host anyway, and a second path
  would have its own writes, sweeps and checks. The value stays recorded where every value is (so
  `secrets set`, `export` and an upgrade carry it); only its delivery changes. On Kubernetes it
  goes to a Secret of its own rather than the release's, so a chart's `envFrom` of that one cannot
  leak it whatever the chart does. Rotation is refused with it: its passes hand the services two
  more values as variables. A `command` provider listing it in its `env` gets its file, as the
  provision hook does.
- **An input chooses a service's image among `images:` keys, not variants of one image** — a
  CPU build and a CUDA build differ in their base and their args, which two image keys already
  express: ship, the build graph's digests, the audit and the mirror stay as they are, each
  choice being an ordinary image. Compose has no conditional key, an input's profile only adds a
  service (the front route, the health check and the endpoint name one), and Docker refuses a GPU
  reservation on a host without the NVIDIA toolkit, so the choice is written into Stowage's own
  override (`stowage-front.yaml`), regenerated at each start from the recorded values, and the
  compose file keeps one of the choices' images so it still runs as it is. The chart resolves the
  key through `stowage.images`, which keeps every key, and owns its GPU request. A GPU choice is
  refused where the kairos shape runs the service: its OS bundle preloads every image, built
  before any input is known, and carries no NVIDIA toolkit.
- **An install pulls the images it runs, and records every key** — one function
  (`runImages`: the compose services of the profiles turned on, each choice's image, the hooks'
  and handoffs') decides what a Docker start pulls and what the check for images gone from the
  engine reads, so a pull and its check never disagree. Every `STOWAGE_IMAGE_<KEY>` stays
  recorded: Compose interpolates the services of a profile left off too, and the re-run turning a
  profile on or choosing another image pulls it through the same path. The mirror and the audit
  keep every image (hosts with different values share them); the VM's OS bundle keeps preloading
  every image.
- **A run without `--dir` acts on the install its `<short>-stow` lives in** — the copy an install
  keeps is run from its own directory (`./<short>-stow --set …`), where a default of `./<name>`
  nested a second compose project, on the same ports, inside the first. The installed copy knows
  its install by its own path; any other installer run from inside an install acts on it, as
  `--dir .` would: a release other than the one the install runs meets the refusals it meets
  there anyway, and `audit` or `sbom export` there reads the installed release, as documented.
  Two installs of the project, the copy's and the current directory's, leave the one meant
  unknown: that is refused, never guessed.
- **A `command` provider's container receives only the keys its `env` lists**, as the provision
  hook's: a readiness or schema probe holding every secret of the install is a leak waiting for a
  bug in the project's tool. One rule (`providers.CheckEnv`, the linter's check of recorded keys,
  the installer's `declaredEnv`/`declaredFiles`) serves the hook and the command, so they cannot
  drift; `env` is required, so a spec states what each reads.

## 13. OpenTofu provider (planned)

An operator who keeps infrastructure in OpenTofu declares a Stowage product's install beside the VM,
cloud or cluster it runs on, in one root. The provider is a separate project
(`terraform-provider-stowage`: the OpenTofu registry takes a public repository of that name) that
reads only the machine interface (§ 6): it decides nothing the installer does not decide, orders no
version, and keeps no copy of a rule. It needs OpenTofu ≥ 1.11 (write-only attributes; OpenTofu has
no `action` blocks, so every operation is a resource's create, update or delete).

**`stowage_install`**, one target per resource:

| | Docker | Kubernetes | Kairos VM |
|---|---|---|---|
| Reached by | the system `ssh`, the target's `known_hosts` line given (strict) | the **provider's** `kubernetes {}` block, never the resource's, named as the helm provider's (`host`, `token`, `cluster_ca_certificate`, `client_certificate`/`client_key`, `exec {}`, or `config_path` + `config_context`): a provider configuration is never saved in state, so the cluster's credentials stay out of it; one provider alias per cluster. It is written to a 0600 kubeconfig for the run and removed after; helm ≥ 3.14 and kubectl locally, on a platform an installer is built for | the system `ssh`, the line from `stowage_vm_seed` |
| Desired release | `installer`: the installer image by digest — an installer carries one release, so the digest is the release | the same | `version` and `channel` (the disk carried the first) |
| Change of release | the new installer's `upgrade` | its `k8s upgrade` | `sudo <short>-stow upgrade --version V --yes`, then the reboot followed: a new `boot_id`, the trial over, `installed` the target; a fallback or a failed boot is an error saving the release that runs |
| Change of a recorded input | the running installer's re-run with `--set` | `k8s upgrade --given -` | `sudo <short>-stow install --set` |
| Delete | `uninstall`, `--data` only with `delete_data` | `k8s uninstall`, the same | forgets the resource: removing a VM is its hypervisor resource's job |

- **Update order**: the inputs first, with the running release's installer, state saved; then the
  release, with the new release's installer (an upgrade keeps every recorded value and refuses
  setting one again). A failure between leaves the reconfigured release in state, and the next plan
  shows the upgrade alone. Inputs a new release adds go with its upgrade.
- **Rollback** only when the desired release is `status.previous` and `allow_rollback` is set: a
  rollback is destructive (it takes the release's own values back, keeps every other, and on the VM
  reboots), so a variable edit never triggers one. Any other older release goes to the installer, whose refusal (exit 3) is the diagnostic.
- **First-install-only settings** (`channel`, `address`, `registry`) changed: a plan-time error
  naming the fix, never a replacement — replacing an install deletes its data.
- **`deletion_protection`** (default true) refuses a destroy; `delete_data` (default false) chooses
  `uninstall --data`.
- **What lands in state**: the SSH connection (host, user, key file or agent, the `known_hosts`
  line), the release, the non-secret inputs; on Kubernetes the namespace and release name alone,
  as the cluster's connection is the provider's configuration. Not in state: secret inputs (write-only, with a
  `secret_inputs_wo_version` that triggers their update), a handoff kit or given values
  (`given_wo`, at create), a decrypted `secrets export` (`secrets_wo`, at create, Docker and the VM;
  on Kubernetes `k8s install --secrets` takes it, which the resource does not pass yet). Read and delete see state alone, so nothing they need is
  write-only. Generated secrets never leave the target.
- **Read** is `status --json`: a VM whose health gate fell back shows its real release, and the next
  plan proposes the upgrade again.
- **Trust**: the first install trusts the digest the operator pinned (as the bootstrap one-liner
  does, § 5.1); the installer verifies every later release with the keys the install trusts.
- **Plan-time checks** (an upgrade's dry run over SSH) are opt-in, and skipped while the target does
  not exist yet (a VM created in the same root).
- **Kubernetes is reached as the helm and kubernetes providers reach it**: the same `kubernetes {}`
  block, in the provider's configuration as theirs is — a resource's attributes are saved in state,
  a provider's are not, and a cluster token in state would outlive its rotation —, so a root that
  creates a cluster (EKS, GKE, AKS) passes its outputs straight in and
  installs on it in the same apply; a kubeconfig file alone could not, as the file does not exist
  at plan time. The provider runs Stowage's `k8s` verbs, never `helm_release`: a chart installed by
  helm alone skips the signature check, the schema barrier, the rollback check, the hook and the
  recorded inputs, which the provider would then have to copy.

**`stowage_vm_seed`** — `vm seed --json`, generated once (a managed resource: the one-time host key
would change at every plan from a data source, and a function must be pure). The customer's own
provider (TrueNAS, a cloud) creates the VM from its user-data, meta-data and disk (the file
`--disk-dir` writes, sized by `disk_gib`, or a cloud's `cloud_image`). The private host key sits
in state until the VM is installed, then `vm host-key` retires it and gives the VM's own key;
state encryption is advised. `secrets_wo` on the VM is a seed made with `--await-secrets`, its
export given over SSH at create; a `byo` certificate, `--tls byo`, given the same way. Stowage
itself creates no VM (§ "Stowage owns no infrastructure state"): the platforms' roots are the
provider's examples, and `vm create` writes the files for an operator who makes the VM by hand.

The provider is released from its repository (GoReleaser, the registry's signed checksums), pushed
only by the org's GitHub App like Stowage, and can be mirrored into the project registry through
OpenTofu's `oci_mirror`. It refuses an installer whose `describe` `format` it does not know.
