# The machine interface

[README](../README.md) · [Documentation index](../README.md#documentation)

What a program (CI, the OpenTofu provider, a script) reads and relies on: one JSON object on
standard output per run with `--json`, a `format` number that moves only on a breaking change, and
an exit status that tells a refusal from a failure. The text output for people is unchanged
without `--json`. This page holds the Docker shape's full description, which the other shapes
share; each shape's own fields and verbs are on its page:

| What | Where |
|---|---|
| `describe --json` — what a release offers, read from the installer alone | [below](#describe) |
| `status --json` on Docker | [below](#status---json) |
| `--json` on the verbs that change an install; the Result object; `absent` | [below](#--json-on-the-verbs-that-change-an-install) |
| `updates --json` on Docker and Kubernetes (the VM's object, `follows` theirs alone) | [below](#updates---json) |
| `kit create --json` on every shape: a kit issued as one JSON object, no file | [kits.md](kits.md) |
| `stowage resolve --json` — a version to its installer's digest, its signature checked, with no project and no install | [below](#stowage-resolve) |
| `stowage resolve --after V --json` — a channel's releases after a version, signed, in the scheme's order | [below](#stowage-resolve---after) |
| `stowage capabilities --json` — what the stowage command offers a program, by name | [below](#stowage-capabilities) |
| `stowage fetch … opentofu DIR --json` — a release's OpenTofu package unpacked, by the digest its signed release artifact names | [below](#stowage-fetch) |
| A backup streamed out (`backup run --output`, `backup export`) and given back (`restore --input`) | [below](#a-backup-streamed-out) |
| A secrets file's `export: true`: whether `--secrets` makes the install made again, read before it runs | [below](#a-secrets-files-export-mark) |
| Exit status: `0` done, `1` failed, `2` unknown (`kit check`), `3` refused | [below](#exit-status) |
| `kit check`'s verdict: its line and its exit `0` proven, `1` not proven (the status its check exited with said in its line), `2` unknown; `vm kit check` over SSH | [kits.md](kits.md) |
| Plain and styled text: when the output for people gets colours, tables and spinners, and when it is plain | [below](#plain-and-styled-text) |
| `secrets export -o -`: the secrets, encrypted to age keys, on standard output (`install --secrets -` takes them back) | [installer.md](installer.md), `secrets export` |
| The VM's `health`: whether the install is ready, as the health gate judges it | [vm.md](vm.md), `health` |
| The installer image: one `<short>-stow` per platform, the release's payload appended to it (its tar, its length, `STOWAGE-PAYLOAD1`) | [publisher.md](publisher.md), "To verify an image" |
| `k8s status --json` and the `k8s` verbs' `--json` | [kubernetes.md](kubernetes.md) |
| `vm seed --json`, `vm host-key --json`, `<short>-stow host-key --json`, `vm vsphere power --json` | [vm-create.md](vm-create.md) |
| The VM's `status --json`, its verbs' `--json`, exit status on the VM, the host daemon's API | [vm.md](vm.md) |
| Following a VM's upgrade or rollback from `status --json` alone | [below](#following-a-vms-boot) |
| The `command` provider contract (programs Stowage calls, not this interface) | [contracts.md](contracts.md) |

These objects are also files, made from the installer's own types by its tests, so they never
differ from what this release prints, indentation included:
[internal/install/testdata/machine/](../internal/install/testdata/machine/) — `describe`,
`status-docker`, `status-k8s`, `status-vm`, `status-refused`, `result` (the verbs' `--json`),
`updates`, `resolve`, `resolve-after`, `capabilities` (`stowage capabilities --json`), `fetch`, `vm-seed`, `vm-seed-disk-only` (`vm seed --json --disk-only`),
`vm-host-key`, `vm-vsphere-power`, `kit-create`, `health`, `schema`, and the VM's `vm-ssh-allow` (`ssh-allow --json`),
`vm-network` (`network --json`), `vm-uplinks` (`uplinks --json`; `status --json` holds it as `uplinks`), `vm-lan` (`lan --json`; `status --json` holds its list as `lans`), `vm-ps` (`ps --json`), `vm-event` (one line of `events --json`,
compact, as each entry is printed), `backup-status`, `backup-settings` and `backup-list`
(`backup list --json`), `backup-remove` (`backup remove --json`). A list holds one element. The audit's report is not among them:
`audit --json` is described with `audit` in [installer](installer.md) and [publisher](publisher.md). Every key is there, each with a
value of its type (a string holds its own key's name, a number `1`, a list one element, a map one
key `key`): what a program's fake installer answers, and what its reader is tested against. A
real `describe --json`, of [examples/full](../examples/full), is
[internal/install/testdata/describe-full.json](../internal/install/testdata/describe-full.json).

## status --json

- `status --json` prints the install's status as one JSON object for a program, the VM's
  `status --json` names (see "The installer on the Kairos VM" ([vm](vm.md))) where they mean the same, and
  never a recorded value, an input's or a secret's, so it can be logged; `status`'s text
  ([installer](installer.md)) is unchanged without it, and nothing else goes to standard output (a warning goes to standard
  error):
  ```json
  {
    "format": 2,
    "name": "notes",
    "installed": { "version": "2.0.0", "revision": 1, "installer": "ghcr.io/acme/notes/notes-installer@sha256:…" },
    "channel": "stable",
    "previous": { "version": "1.0.0", "revision": 1, "installer": "ghcr.io/acme/notes/notes-installer@sha256:…" },
    "inputs": ["ADMIN_EMAIL"],
    "registry": "ghcr.io/acme/notes",
    "short_name": "notes",
    "address": "127.0.0.1",
    "registry_ca": "sha256:…",
    "services": [{ "service": "api", "state": "running", "health": "healthy", "image": "…", "exit_code": 0, "id": "…" }]
  }
  ```
  `format` is the machine interface's version, `2`, moved only on a breaking change (a reader
  refuses one it does not know; format 2, from Stowage 0.64.0, replaced the host key fields of
  `vm seed --json` and `host-key --json` by the `host_keys` list, every other document alike in
  both); `name` is the project; `installed` the release the install runs (`version`, `revision`) and
  `installer`, its installer image by the digest its release manifest records; `channel` the
  channel the install follows: the first install's `--channel`, else the channel the installed
  release's manifest records, as the installer that carries it tells it (the one run, else the one
  the install keeps; absent when neither carries the installed release);
  `installing` (`true`, absent otherwise) while the first install has not finished, and
  `install_failed` the first line of the error its last run failed with; `previous` the release
  `rollback` goes back to, with its `installer`, `null` when the install keeps none (before an
  upgrade, after a rollback) or keeps the release installed (an upgrade or a rollback that
  stopped, which `rollback` finishes on it) — never the release `installed` names; `inputs` the keys of the inputs the install
  records, sorted (`[]` when none), whichever release declared them: the install lists them in
  `.env` as `STOWAGE_INPUTS` (comma-separated, not a value compose or a hook reads) at the first
  install, each re-run, upgrade, rollback and provision, keeping the keys its record already
  listed — so after a rollback an input only the newer release declares, whose value the install
  keeps, is still listed —, together with those the installed release's spec declares when the
  installer that carries that release reads it. Absent (unknown) when neither tells: an install
  made before the list was recorded, whose release no installer read carries — none kept, or the
  kept one's spec does not load in this Stowage (logged once: `the installer the install keeps,
  <path>: …`, as any kept installer that does not read; none kept is said by the field alone); `registry` the image prefix the install pulls from,
  as its first install recorded it (`--registry`, else the release's: `STOWAGE_REGISTRY` in
  `.env`); `short_name` the `<short>` of the installer the install keeps, `<dir>/<short>-stow`
  (`STOWAGE_SHORT_NAME`); `address` the loopback address the first install recorded (`--address`,
  else `127.0.0.1`; `STOWAGE_LOOPBACK_ADDRESS`); `registry_ca` `sha256:<hex>` of the registry CA
  the install keeps (`registry-ca.pem`, the `--registry-ca` file as given), absent when it keeps
  none — so a program compares what it would give with what the install holds; `restore_awaited` (`true`, absent otherwise) while
  an install given an export by `--secrets` awaits its data (from Stowage 0.48.0 every one whose release runs
  backups, whose hook is given the export's provision values, or with a secret's `finish_check`: until `restore` loads a backup,
  or `provision` or `reset-db` ends the wait; meanwhile no start waits for its stack to be ready —
  the install made again exits 0 on a stack whose readiness hangs on its data, and so do Docker's
  upgrade, rollback and a secret's rotation or change, unless the project's compose file makes a
  service wait for that one to be healthy (`depends_on` `condition: service_healthy`, which Compose
  waits for); a VM's upgrade is judged whole on its boot on trial, and goes back when the
  readiness needs the data — and what ends the wait fails when the stack does not become ready;
  `restore` and `provision` remove the mark before their start, so a failure past it leaves
  `restore_awaited` absent), `front_waits` (`true`, absent otherwise; Docker and the
  VM, Stowage 0.50.0 or later) while it does in the `acme` or `dns-cloudflare` mode, its front held
  until the restore brings its certificates back (its routes not served meanwhile), `made_again` (`true`, absent otherwise; Docker and
  the VM, Stowage 0.48.0 or later) for an install made by `--secrets` from another install's
  export (a file with `export: true`, which `secrets export` writes from Stowage 0.49.0; a file
  without it seeds a plain install), recorded before its `.env` and kept for good, and `volumes_split` while a restore left the
  volumes half restored — not while a restore runs (it holds the install's host lock), as on the
  VM; `services` the stack's services as the VM's `ps --json` gives them
  (`service`, `state`, `health`, `image`, `exit_code`, `id`, `oom_killed`, `mem_limit_bytes`,
  `restarts`; a service the stack declares with no container is `"state": "missing"`, and a
  `compose run` container is left out), `null` with `services_error` saying why when Compose
  cannot list them. The
  installer image is recorded in `.env` as `STOWAGE_INSTALLER`, with `STOWAGE_INSTALLER_RELEASE`
  the release it was recorded for (`<version>/<revision>`), by the install and each upgrade,
  read from the release manifest of its release under its tag in the registry the install pulls
  from (`<prefix>/<name>-release`, this installer's version and revision, signed by a key the
  installer carries when it carries any); the upgrade keeps the replaced release's with it for
  `rollback`, which takes it back. It is absent — never guessed — where it was not read: an
  `--offline` install, a registry that holds no release manifest (logged: `the release's
  installer image is not recorded (status --json leaves it out): …`), an install made before it
  was recorded, or one recorded for another release than the one reported (`installed`: the
  release `.env` records; `previous`: the one `.stowage-prev/state.json` records), as an
  installer that does not record it leaves the replaced release's. Refused (exit 3): a directory
  with no install, which prints one object on standard output: `{"format": 2, "refused":
  {"reason": "… holds no install", "fix": "…", "absent": true}}` — `absent` tells "nothing
  installed here" from any other refusal. Failed (exit 1, nothing on standard output): a recorded
  revision that is no number, a kept record (`.stowage-prev/state.json`) that does not read,
  naming the file, and an `.env` or a `registry-ca.pem` that cannot be read (a permission). An install of another project is
  not refused: `name` says whose it is.
- `status --json --values` (Docker, `k8s status`, the VM's `status`) adds `values`, what the
  install records that a configuration gives again, so a program that takes over an install
  compares its configuration with it; `--values` without `--json` is refused (`--values goes with
  --json`). It prints recorded values, never a secret's:
  ```json
  "values": {
    "inputs": { "ADMIN_EMAIL": "admin@example.org", "STOWAGE_ACME_EMAIL": "ops@example.org" },
    "tls": "acme",
    "domains": { "app": "notes.example.org" },
    "http_port": 80,
    "https_port": 443,
    "acme_ca_root": "sha256:…",
    "pull_login": true
  }
  ```
  `inputs` the recorded inputs the installed release declares, and those of the recorded TLS
  mode (`describe`'s `tls_inputs`; one an earlier mode left is not listed), that are not secret,
  by key (`{}` when none); a file input, or any value recorded as a file, as `sha256:<hex>` of its
  content, as a program hashes the file it would give, never the content (`""` for a file input
  left empty; left out when what is recorded is not a file's: not known) — not the shorter digest
  the logs print. A route's domain input the project declares itself (not secret) is in `inputs`
  (empty included), and in a TLS mode, when it holds a domain, in `domains` too, the same value:
  one key, which `--set KEY=` and `--domains route=` both record; a file's value is never a
  domain (left out of `domains`). `tls`
  the front's mode as recorded (`none` for loopback mode); in a TLS mode `domains`, each route's
  domain (the front's routes and the L4 routes it terminates), and `http_port` and `https_port`,
  the host ports the front publishes in that mode (`--http-port`, `--https-port`; a front of L4
  routes alone publishes plain HTTP for `acme`'s challenge only), and in `acme` and
  `dns-cloudflare` `acme_ca`, the ACME directory `--acme-ca` gave (left out for Let's Encrypt's),
  and `acme_ca_root`, `sha256:<hex>` of the root `--acme-ca-root` gave, as the install holds it
  (as a file input's; left out when it holds none), or `acme_ca_root_error`, why the root held
  cannot be read (left out when it can);
  in loopback mode `ports`, each
  front route's loopback port (`--ports`; an L4 route's host port is the spec's): a recorded port
  that is no port (not a number 1..65535 written plainly, without a sign or a leading zero) is
  left out, not known; a domain the project declares secret
  is left out; each left out when it holds nothing, and all of them without a front, as on Kubernetes.
  `pull_login` (always there) is whether the install holds a pull login (`--registry-login-file`,
  `registry-login`; on Kubernetes the pull Secret holding the login a run gave), never the login
  nor its host (`status --json`'s `registry_login` names the host): `false` too when the login held
  cannot be read, which `pull_login_error` says (left out when it can) — on Docker and the VM the
  text of `status --json`'s `registry_login_error`; on Kubernetes, which has no
  `registry_login_error`, `the pull Secret <release>-stowage-pull cannot be read: …` (kubectl's
  read failing) or `… holds a login that does not parse: …`, never the login. `values` is left out
  when the spec of the release installed cannot be read — what is secret is not known —, though
  `inputs` may still list the keys the install recorded; on Kubernetes when the installer run
  does not carry the release installed (as `inputs`); and before the VM's first install.
  On the VM the daemon serves it (`GET status?values=true`, a boolean: `1`, `true`, `0`, `false`…;
  another value is answered 400) on the operator's socket alone: the app socket answers any
  `values` query 403.
## describe

- `describe` prints what the release this installer carries offers, read from the installer alone,
  with no install and no `--dir`: the release, its channel (`""` from the `<short>-stow` inside a
  VM, whose OS bundle serves every channel it is tagged on: the VM's channel is `status`'s), its shapes, each input and the settings
  only a first install takes. It applies to every shape: the installer that runs `k8s` and `vm create`
  is the same binary, so it describes the Kubernetes and VM releases too (the `<short>-stow` inside
  a VM, which the OS bundle carries, has its own `describe` of the release that OS carries, see
  "The installer on the Kairos VM"). Without `--json` it prints a
  short summary for people (`<name> <version> (revision N), channel C`, `shapes`, an `input` line
  per input, `first install only: …`). `--json` prints the machine interface, one object, which
  programs read instead of the text:
  - `format`: the interface's version, an integer, 2; it moves only on a breaking change (a field
    removed, renamed or given another meaning), never when a field is added, so a reader refuses a
    format it does not know.
  - `name`, `release` (`{version, revision}`), `channel`: the release's, from its manifest.
  - `stowage_version`: the Stowage release that built the installer, as its release manifest
    records it (`""` when it records none), as `--version` prints it: a program tells what an
    installer offers by it without running another verb.
  - `capabilities`: what this Stowage offers that a program would otherwise tell by comparing
    Stowage versions, sorted names, each given where it holds: a name for the VM's OS whatever
    shapes the release declares (it says what its VM would do, on a release with no `kairos`
    shape too), a name for a verb only by an installer that runs it; a program tests a name,
    never orders versions. A name is added
    with its feature and is not removed while `format` stays; an installer from before Stowage
    0.58.0 gives no `capabilities` key, which tells nothing (go by `stowage_version` there).
    `ssh-allow`: a VM of this release keeps the SSH sources `ssh-allow set` gave over its seed's
    at every boot. The name is given from 0.58.0; the behaviour it names came with the
    `ssh-allow` verb in 0.50.0, so an OS from 0.50.0 to 0.57.x behaves so without naming it: on a
    running VM, the verb answering is the test. `backup-open` (from 0.77.0; the flags are 0.74.0's): this
    installer's `backup config` takes `--open` and `--close`, and its `--json` says `open`.
    `backup-remove` (from 0.77.0): this installer has `backup remove`, on a release that takes backups.
    `upgrade-metered` (from 0.77.0; the flag is 0.74.0's): a VM of this release upgrades over a
    metered uplink with `upgrade --metered`. `vsphere-power` (from 0.61.0): this installer
    runs `vm vsphere power` — given by the operator's installer of a release with a `kairos`
    shape (the one a seed's `ctl_path` names), never by one without it, nor by a VM's own.
    `stack-ipv6` (from 0.67.0): this installer's `vm create` and `vm seed` take `--stack-ipv6`,
    the stack's IPv6 apart from the VM link's — given by the same installers as `vsphere-power`.
    `vm seed --json` gives the same list ([vm create](vm-create.md)).
  - `short_name`: the `<short>` of `<short>-stow`, the installer's name, so a program finds the
    installer an install keeps, `<dir>/<short>-stow`.
  - `shapes`: the shapes the spec declares, in the order `docker`, `kubernetes`, `kairos`.
  - `inputs`: the spec's inputs in the spec's order (the form's), each `{key, type, secret,
    required, optional, shapes, when, advanced, as_file, profile, prompt, default}` as `inputs`
    declares it, every field present: `type` is `text`, `file` or `pem`; `as_file` is true for a
    secret input delivered as a file; `shapes` is `[]` for an input of every
    shape; `when`, `profile`, `prompt` and `default` are `""` when the spec gives none. A secret
    input's `default` is never printed: the key is left out.
  - `tls_inputs`: the inputs Stowage adds to the project's in a TLS mode of the front (`--tls`),
    in the form's order, each with an input's fields and `tls_modes`, the modes the release's
    front offers (`front.tls_modes`) that ask for it: `STOWAGE_ACME_EMAIL` (`acme`,
    `dns-cloudflare`) and the secret `STOWAGE_CLOUDFLARE_API_TOKEN` (`dns-cloudflare`), each left
    out when no mode offered asks for it; their `shapes` are the spec's but `kubernetes`, where the
    chart's ingress owns the certificate. `[]` without a front, or with the `kubernetes` shape
    alone. A program gives them as it gives `inputs`: the
    token as a secret, never on a command line. Without `--json` each is an `input` line after the
    project's, tagged `tls MODES`.
  - `first_install_only`: the settings an install records at its first run and a re-run refuses,
    `["address", "registry", "registry_ca", "channel"]` (`--address`, `--registry`,
    `--registry-ca`, and the VM's `install --channel`).
  - `registry`: the prefix the release's images are pulled from when no `--registry` (or
    `--image-registry`) gives a mirror: the spec's `registry.prefix`.
  - `routes`: the front's routes in the spec's order, each `{name, loopback_port}` — the names
    `--ports route=port` takes, and the port each binds in loopback mode when `--ports` gives
    none (`front.loopback_ports`; left out when it gives none); `[]` without a front.
    `l4_routes`: the `l4` routes, each `{name, protocol, port}` — host ports no flag moves; `[]`
    when none. A program compares a release's routes with the installed one's to tell a route an
    upgrade adds from one the install holds.
  - `handoffs`: the kits the release issues ([kits](kits.md)), in the spec's order, each `{name,
    for, instance, ask, gives, check}`: `for` the project whose install takes the kit, `instance`
    the question naming the instance (`""` when the handoff's name is the default), `ask` each
    question `{key, prompt, secret}` (a secret answer goes in a `kit create --json` request or an
    `--answers` file, never `--set`), `gives` the keys its kit gives (by the target's input names,
    or `KIT_TLS_*` for the target's front), `check` whether `kit check` can prove a kit taken; `[]`
    when none. A program issuing a kit reads it to build the request, and to tell the keys a kit
    gives from the ones it gives itself.
  - `secrets`: the secrets the release generates (`secrets` in its spec), in the spec's order,
    each `{key, rotate, settable, as_file, finish_check}` — never a value. `rotate` and `settable` hold one key
    per shape the release declares (`shapes`'s names): `rotate` is how `secrets rotate KEY` changes
    the secret there — `passes` (`rotation: true`: `--stage`, the swap, `--finish`), `replace`
    (`replace: true`: one pass, `--yes` to confirm without a terminal; Docker and `kairos` alone,
    as `k8s secrets rotate` takes the three passes alone) or `none` (refused, exit 3); `settable`
    whether `secrets set` records a value the operator chooses there (`settable: true`; never on
    `kubernetes`, which has no `secrets set`). `as_file` is whether a service reads it from a
    file. `finish_check` is whether the release's own check must agree before `--finish` drops the
    previous value: a `--finish` it refuses (exit 3; on the VM 1, its job failed) changed nothing and is run again later, the
    passes before it kept. `[]` when none. A program rotating a secret reads it to pick the passes on its shape, or
    to refuse a key before it runs one:
    ```json
    { "key": "SESSION_SECRET", "rotate": { "docker": "replace", "kubernetes": "none" },
      "settable": { "docker": false, "kubernetes": false }, "as_file": false, "finish_check": false }
    ```
  Without `--json`, a `route` line per route (`route     NAME (loopback port N)`), an `l4 route`
  line per L4 route (`l4 route  NAME (PROTOCOL/PORT)`), a `handoff` line per handoff
  (`handoff   NAME (for PROJECT, gives KEY,…[, checked])`), a `secret` line per secret
  (`secret    KEY (rotate SHAPE=WAY …[, settable SHAPE,…][, as file][, finish checked])`), `registry  PREFIX` and `stowage   VERSION`
  (the Stowage that built the installer; left out when its manifest records none) come before
  `first install only: …`.

## updates --json

- `updates --json` (Docker) and `k8s updates --json` print the release an upgrade would move to
  as one object, the VM's `updates --json` object ([vm](vm.md)) without its VM-only fields and
  with `follows`, and
  nothing else on standard output:
  ```json
  {
    "channel": "stable",
    "current": { "version": "1.0.0", "revision": 1 },
    "target": { "version": "1.1.0", "revision": 1 },
    "available": true,
    "changelog": "…"
  }
  ```
  `current` is the release the install runs, `target` the one found (the latest revision of the
  channel's pointer's version, or of `--version`'s), `available` whether an upgrade moves to it (after `current`,
  with an installer, on the channel the install follows); `follows` (Docker and Kubernetes
  only: the VM's `upgrade` takes `--channel`), present only when `--channel` named another
  channel and the release found there comes after `current`, is the one the install follows, which `upgrade --version`
  reads alone (`available` is then `false`); `no_installer` (`true`, Docker and
  Kubernetes only, left out otherwise): `target` comes after `current` on the install's channel
  but was published without the installer `upgrade --version` fetches (`available` `false`); `changelog` is left out when the release has none. A run that
  fails or is refused prints no object, only its error, and exits as any run does (below).
  The object has no `format` number, as the VM's, which its host daemon answers and the VM prints
  as is.

## stowage resolve

- `stowage resolve <prefix>/<name>-installer <version>|latest --key FILE [--key FILE]… [--channel C]
  [--revision N] [--registry-ca FILE] [--allow-yanked] --json` is the publisher's
  ([publisher](publisher.md)), for a program that pins releases before anything runs them (a
  deploy tool writing an OpenTofu root, a CI job): it reads the registry alone, with no project's
  checkout and no install, and prints one object, nothing else on standard output:
  ```json
  {
    "format": 2,
    "name": "notes",
    "release": { "version": "2.0.0", "revision": 1 },
    "channel": "stable",
    "installer": "ghcr.io/acme/notes/notes-installer@sha256:…",
    "opentofu": "ghcr.io/acme/notes/notes-opentofu@sha256:…",
    "stowage_version": "0.57.0",
    "signed_by": "sha256:…",
    "yanked": false,
    "changelog": "### Added\n- …\n"
  }
  ```
  `format` is the interface's version, as `describe`'s; `name` the project; `release` the release
  found (`latest`, with `--channel` alone: the version the channel's pointer names, the pointer's
  signature checked, then as any version): `<version>`'s latest revision on the channel signed by a `--key` (`--revision N`: that
  one), a revision not yanked before a yanked one, as `upgrade --version` takes it; `channel`
  `--channel`, else the one channel holding such a release (a copy no `--key` signs counts
  nowhere; a signed one yanked counts, refused unless `--allow-yanked`, and named
  `(yanked there)` in the channels the refusal lists; yanked on each, the yank is the refusal); `installer` the installer image its
  signed release manifest names, by digest, in the repository given — the registry holds it;
  `opentofu` the release's OpenTofu package, `<prefix>/<name>-opentofu@sha256:…`, as its signed
  release artifact names it (its `dev.stowage.opentofu` annotation; `""` for a release without one,
  and from a `stowage` before 0.58.1 for a release 0.58.1 or later shipped, which that one's
  `fetch` refuses as published without a package: read them with 0.58.1 or later; not read from the registry: `stowage fetch`
  reads it); `stowage_version` the Stowage that built the release, as its manifest records it (`""` when it
  records none), what `describe --json` gives of its installer; `signed_by` `sha256:<hex>` of the
  DER public key (SubjectPublicKeyInfo) of the `--key` whose signature the release carries — what
  `openssl pkey -pubin -in FILE -outform DER | sha256sum` prints of that file —, so a program
  tells which of its keys signed, or, for a `--key` that is a workflow's identity, the name its certificates carry with the
  tag's form in place of a tag (`https://github.com/acme/notes/.github/workflows/release.yml@refs/tags/v{v}`); `yanked` `true` only with `--allow-yanked`, which resolves a
  yanked release instead of refusing it; `changelog` the release's section of the project's
  changelog, as its signed manifest records it, left out when it records none (a `stowage` before
  0.62.0 never gives it: test `release-discovery` in `stowage capabilities`). Each `--key` is the only trust: the keys a release
  carries are not read. A `--key FILE` holds a PEM public key or, for a project signing with
  `cosign-keyless` ([publisher](publisher.md)), its release workflow's identity as one JSON object, every
  field required and any other refused (a `stowage` naming `keyless-identity` in its capabilities):
  ```json
  {"kind":"github-workflow","issuer":"https://token.actions.githubusercontent.com","repository":"acme/notes","repository_id":123456789,"owner_id":1234567,"workflow":"release.yml","tag":"v{v}"}
  ```
  Exit `0` resolved; `3` refused, the reason and what to do on standard
  error and no object (no revision signed by a key given, no such version or revision on the
  channel or in the repository, `latest` without `--channel`, a channel without a pointer, a
  pointer no key given signs, a yanked pointer, `--revision` with `latest`, a version signed on several channels without `--channel`, a
  `--channel` that is no channel name, a version no scheme of the repository's releases takes, a yanked release without `--allow-yanked`, a release published
  without an installer, a release manifest of the repository needing a feature this `stowage` lacks
  ([A release's needs](#a-releases-needs))); `1` failed (the registry not read, a release manifest of the repository
  that does not decode (from a newer Stowage: resolve with that one), the installer not in the registry, a signature that could not be checked (a referrer not
  read, or one gone between two reads of it), a pointer its release's tag no longer holds (a yank or a
  rebuild under way: try again once it ends), a pointer naming another project's or channel's release, a `--key` or `--registry-ca` file that cannot be read
  (or no `--key` at all), a `--registry-ca` that is no PEM certificate, a key file that is no public key nor workflow identity, an
  argument that names no installer repository, `--revision` under 1, a test release's flag:
  `--test-*` or `--shapes`).

## stowage resolve --after

- `stowage resolve <prefix>/<name>-installer --after V --channel C --key FILE [--key FILE]…
  [--registry-ca FILE] --json` lists, for a deploy tool, what is newer than the release it pins
  (see `resolve --after` in [publisher](publisher.md)): one object, nothing else on standard
  output:
  ```json
  {
    "format": 2,
    "name": "notes",
    "channel": "stable",
    "after": "1.0.0",
    "releases": [
      { "version": "1.2.0", "revision": 2, "yanked": false, "changelog": "### Fixed\n- …\n" },
      { "version": "1.3.0", "revision": 1, "yanked": true }
    ]
  }
  ```
  `after` is `V` as given; `releases` the channel's versions after `V` in the release scheme's
  order (`[]` when none), each its latest revision signed by a `--key`, not yanked before yanked:
  `yanked` `true` when every signed revision is; `changelog` as `resolve`'s, left out when none. A
  release a deploy tool picks from the list is then taken with `resolve` (or `fetch`) by its
  version, as any (a release published without an installer is listed: `fetch` takes it,
  `resolve` refuses it). Exit `0` listed; `3` refused, `1` failed, as [publisher](publisher.md) lists.

## stowage capabilities

- `stowage capabilities --json` names what the `stowage` command offers a program running it
  without a project:
  ```json
  { "format": 2, "stowage_version": "0.76.0", "capabilities": ["keyless-identity", "release-discovery"] }
  ```
  `stowage_version` this `stowage`'s version; `capabilities` sorted names, added with their feature
  and never removed while `format` stays — a program tests a name and never orders Stowage
  versions: `keyless-identity` (from 0.76.0: `--key` takes a workflow's identity), `release-discovery` (`resolve` takes `latest` and `--after` and gives `changelog`;
  `fetch` takes `latest`). A `stowage` before 0.62.0 has no `capabilities` command (it fails, exit
  `1`): none of them. Exit `0`.

## stowage fetch

- `stowage fetch <prefix>/<name>-installer <version>|latest opentofu DIR --key FILE [--key FILE]…
  [--channel C] [--revision N] [--registry-ca FILE] [--allow-yanked] --json` is the publisher's
  ([publisher](publisher.md)), for a deploy tool that applies a product's OpenTofu roots: it
  takes the release exactly as `stowage resolve` does (the same arguments, flags, refusals and
  failures; the release need not name an installer), reads the OpenTofu package its signed
  release artifact names by that digest (its `dev.stowage.opentofu` annotation; the release
  artifact's signature vouches for it, as for every artifact an install reads; a release a
  Stowage from 0.58.1 shipped is read so by a `stowage` from 0.58.1 alone), and unpacks it into `DIR`, then prints one object, nothing else on standard
  output:
  ```json
  {
    "format": 2,
    "name": "notes",
    "release": { "version": "2.0.0", "revision": 1 },
    "channel": "stable",
    "opentofu": "ghcr.io/acme/notes/notes-opentofu@sha256:…",
    "dir": "deploy",
    "signed_by": "sha256:…",
    "yanked": false
  }
  ```
  `format`, `name`, `release`, `channel`, `signed_by` and `yanked` are `resolve`'s; `opentofu`
  the package unpacked, by digest; `dir` `DIR` as given. `opentofu` is the only artifact it
  fetches (another word is an error). Exit `0` unpacked; `3` refused, the reason and what to do on
  standard error and no object: `resolve`'s refusals but the one of a release without an
  installer, a release published without an OpenTofu package, and a `DIR` that exists or does not
  name a new one in an existing directory; `1` failed: `resolve`'s failures but the installer's,
  `DIR`'s parent not readable, the package not in the registry, a manifest there that is not an
  OpenTofu module package of one zip layer, a zip that does not unpack (see `fetch` in
  [publisher](publisher.md)). On any failure `DIR` is not made.

## `--json` on the verbs that change an install

- **`--json` on the verbs that change an install**, for a program: the install and its re-run,
  `upgrade` (`--version` too), `rollback` and `uninstall`, and on Kubernetes `k8s install`,
  `k8s upgrade` (`--version` too), `k8s rollback` and `k8s uninstall`. The run prints one object
  on standard output at its end, and nothing else there: what it prints for people otherwise (the
  running line, the endpoint and the tips, `--dry-run`'s values and helm command, "already runs",
  `release R in NS runs …`, `kept: …`) goes to standard error with its log. Asking still works on a
  terminal; give `--no-input` (and `--yes` where it confirms) for none.
  ```json
  {
    "format": 2,
    "result": "done",
    "release": { "version": "2.0.0", "revision": 1 },
    "refused": { "reason": "…", "fix": "…", "absent": true }
  }
  ```
  `result` is `done` when the run changed the install, `nothing` when it had nothing to do (the
  install already runs that release), was a `--dry-run`, or was refused; `release` the release
  installed once the run ended (`.env`'s in the directory `--dir` names on Docker; on Kubernetes
  the one the helm release's values record while helm lists it deployed), absent when none is (a
  refused first install, an install of another project, after an uninstall, a release failed
  or pending); `refused` only on a refusal:
  `reason` the message the error line prints, naming the specifics; `fix` advice for the
  operator, what to run or change — a program shows it, never runs it (where another installer
  answers, it names that installer, run in this one's place with the same arguments). `fix` is
  chosen for the shape that refused, and is absent when no advice holds there (on the VM, see
  "Exit status and `--json` on the VM" in [vm.md](vm.md)): the run is still refused, exit 3. `absent` (`true`, left
  out otherwise) says the refusal is that no install is there: no install's `.env` in the
  `--dir` on Docker (none, or one without `STOWAGE_NAME`, which the installer did not write: see
  "What makes a directory an install" in [installer](installer.md)), no helm release in the namespace on Kubernetes (`k8s upgrade`, `--version` too, and `k8s
  rollback`; never `k8s uninstall`, whose "nothing to uninstall" does not tell what helm keeps of a
  release — read `k8s status --json`) — never an install of another project or a release not from
  Stowage's chart. On the VM, a verb that needs the install, run before the first install (`ps`,
  `logs`, `restart`, `backup run`, `restore`, `rollback`, …), is refused, `absent` true (`<name>
  is not installed yet: \`sudo <short>-stow install\` installs it`, its fix `sudo <short>-stow
  install`, exit 3): the host daemon answers it 409 with `absent` and the verb's client carries
  it; `upgrade` and `updates` still serve a VM whose first install did not run or was refused
  ([vm](vm.md)), and `status --json` answers before the first install, `installed` `null`. A Docker
  host's `backup`, `backup config` and `restore` verbs answer the same refusal with Docker's
  words and fix (`<dir> holds no install`, the directory absolute, `install first, or give the
  --dir of the install`) for a `--dir` that does not exist, is no directory or lies under a file,
  before the daemon of their process is made (nothing is made there); whatever fails as that
  daemon is made is reported as itself (an interruption, an exit status kept), never as an
  unreachable daemon. A `--dir` that is a directory is the verb's to judge (its daemon's lock
  files are made there first): the backup timer's `backup run` still skips one whose install is
  not made. The k8s refusal of a missing release is one on every verb: its reason and its fix
  name the install to run, with what this run was given that the install takes
  (`--image-registry`, `--registry-ca`, `--image-pull-login`, `--values`, `--unsafe-sysctls`,
  `--no-provision`; never `--dry-run`, as the install named is the one to run, nor `--timeout`,
  each verb's own), the fix adding `, given the inputs this run was given (…)` when it was given any
  (never a value); `k8s upgrade --version V` says `… to upgrade to V`.
  A run that
  fails prints no object, only its error. `upgrade --version --json` passes `--json` to the
  installer it fetches, which prints the object; the run that fetched it prints none and exits
  with that installer's status (an installer from before 0.34.0 refuses the flag).
## A backup streamed out

`backup run --output FILE|-` and `backup export OBJECT -o FILE|-` (Docker and the VM; the full
description is [vm.md](vm.md)'s "Backups kept on the host, and pulled over SSH") write one archive
to FILE or standard output, which then holds the archive alone: a tar of the backup's objects as
stored, age-encrypted, its seal first, then the volumes' archives, and the dump (or a `volumes-age-rclone`
backup's manifest) last. Under `--json`, standard error ends with one JSON line naming it:

```json
{"object": "notes-full-20261010T030000Z-1.0.0-r1.pgdump.age", "sha256": "…", "bytes": 1048576, "release": {"version": "1.0.0", "revision": 1}}
```

`sha256` and `bytes` are the archive's, as written; `release` is the one the backup was taken
from, which `restore --input` requires the install to run. A run that exits `0` wrote the archive
whole; one cut short exits `1`. `restore --input FILE|- --identity FILE` takes it back, refused
(`3`) unless it is exactly one whole backup of the release the install runs. It takes a dump an
upgrade took (`snapshots/`) too, the database alone, a plain one without `--identity`
([installer](installer.md)).

## A secrets file's export mark

A decrypted secrets file (its format: `--secrets` in [installer.md](installer.md)) says by itself
what `--secrets` makes of it: a file whose top-level mapping holds `export: true` — which `secrets
export` writes from Stowage 0.49.0 — is an export; any other file is a new install's secrets. On
Docker and the VM (`install --secrets`, `vm create --secrets`, a seed's `--await-secrets`) an
export makes the install made again (`status --json`'s `made_again`, and `restore_awaited` while
it awaits its data), and a new install's file makes a plain install; on Kubernetes (`k8s install
--secrets`, [kubernetes.md](kubernetes.md)) only an export may give provision values; on every
shape only an export may hold a `given` section (the inputs and TLS material the install was
given) or a `front` section (its TLS mode and ACME directory). A program
that must know it before the install runs (a plan, with nothing installed yet to ask) reads that
one key of the file, as YAML, and leaves the rest to the installer, which refuses a file it cannot
take. The mark is part of this interface: changing what it means, or what tells an export from a
new install's file, is a breaking change.

## Following a VM's boot

- A program following a VM's `upgrade` or `rollback` (or any reboot) reads the VM's `status
  --json` alone ([vm](vm.md)), never the event journal: the boot it reads is a new one when
  `boot_id` differs from the one before the reboot, and it is over when `boot_settled` is
  `true` (the boot unit and the health gate both ran to an end). Then:
  - `boot_judged` absent, on an install, and no `boot_judged_error`: the health gate ended
    without a verdict — a failure to report now, not to wait out (`journalctl -u <name>-health`
    on the VM tells why). With `boot_judged_error`, the verdict cannot be told (this boot's id or
    the journal cannot be read).
  - `not_installed`: the gate ran before the first install (one given over SSH after it):
    nothing was judged in this boot; the install's `installed` and `installing` tell the rest.
  - `boot_judged.verdict` `healthy`: the boot is kept; `installed` is the release it runs.
  - `went_back` with `reboots` `true`: the gate reboots into the passive system — wait for the
    next `boot_id`, whose boot goes back to the release the upgrade replaced.
  - `went_back` with `reboots` `false`: no reboot comes from the gate (marking the boot failed,
    or the reboot failed: `error` says which); the next boot, whenever it comes, falls back.
  - `kept_unhealthy`: the boot keeps running unhealthy, `kept` saying why (going back refused,
    no passive system, a boot not on trial); `failed_boot` names its diagnostics.
  While `restore_awaited` is `true`, a boot not on trial is judged without the stack's readiness
  (its boot unit and release alone): `healthy` says no more than that; what ends the wait
  (`restore`, `provision`, `reset-db`) judges the readiness, and fails when the stack does not
  become ready. A boot on trial is judged whole.
  `installed`, `on_trial`, `fallback` and `failed_boot` are then final for that boot. A rollback's
  boot of the passive system is not on trial: the gate still judges it, `on_trial` `false`.
- `registry_login` (Docker's `status --json` and the VM's) says the install holds its own login
  for a host, the release's own registry's or its mirror's (the host, never the login;
  `registry-login`, [installer](installer.md), [vm](vm.md)): a program that gave one reads it
  back there; `registry_login_error` when the file held cannot be read (naming it and the fix).
- `ca_warnings` (Docker's `status --json` and the VM's), absent when empty, is the text of each
  warning about a CA with a P-256 key the install holds or its front serves (the byo chain and its
  `--ca`, the chain read from the front, the client CA), as `status` prints it
  after `warning: ` ([installer](installer.md), "P-256 CAs").

## A release's needs

A release manifest names the features its reader must have (`needs`, [publisher](publisher.md)):
the reader that lacks one refuses the release before it reads the rest, so a consumer never
compares Stowage versions. `stowage resolve` (`--after` included) and `stowage fetch` exit `3`, and
an installer's `updates` and `upgrade --version` refuse it (exit `3`; `refused` under `--json`):
the reason `the release needs <features>, which this Stowage does not read (Stowage <version>
published it)` and the fix `read it with Stowage <version> or later: its stowage command, or the
release's own installer` (on a VM, whose OS's installer reads every release it moves to: `upgrade
the VM first to a release Stowage <version> or later published that this VM still reads (upgrade
--version <it>), then to this one`). A program running them relays that refusal as it relays any other.
The installer's own manifest, or the kept installer's, needing a feature is no refusal: that
installer runs it, and this one fails (exit `1`: `its release manifest needs …, which this installer
does not read: run that installer`). A
reader before Stowage 0.65.0 does not read `needs`: it fails on such a manifest as on any it does
not decode (exit `1`).

## Plain and styled text

The text output for people is styled only on a terminal: colours, bold headings, `warning:` and
the error's prefix (`stowage:`, `error:`) in colour, tables laid out by lipgloss (`stowage plan`,
`stowage releases`, `backup list` on the VM), the key column of `status` (every shape), and a
spinner on standard error while `stowage releases` and `stowage verify` read the registry. On the
publisher's side, styled too:

- `stowage ship` and `stowage promote`: their log on standard error is a checklist — a header
  line as each step starts (`plan`, `image <key>`, `os bundle`, `disks`, `opentofu`, `chart`,
  `installer`, `audit`, `tags`, `release`, `verify`, `channel`, `cleanup`; a promotion's `source`
  first), the log's lines indented under it, a `warning:` in colour, and once the run ends the
  steps ticked, each with its warnings counted, the one a failed run stopped in marked. Docker's
  build output streams to the terminal as Docker writes it, between the header lines. A large
  blob's chunked push (a disk) is a progress bar with its bytes on the last line, in place of the
  `push …: … of … (… %)` lines a plain log gets every 30 seconds; its retries and its end are
  logged as lines all the same;
- a spinner while `stowage yank`, `prune`, `audit`, `sbom export`, `resolve` and `fetch` read or
  write the registry or scan; a line logged meanwhile (a registry download's resume, a warning)
  erases the spinner's line first and is printed above it, never on the same line;
- a disk a ship downloads from the registry to register on a cloud is a progress bar too;
- `stowage audit`'s verdict, each module's state and every count in its severity's colour
  (critical and high as errors, medium as a warning, the lower ones dimmed), `audit --all`'s
  severities likewise; each block's advisory table with a bold header, its cells coloured
  (described with `audit` in [publisher](publisher.md)) and its descriptions cut to the
  terminal's width;
- `stowage lint`'s (and a refused ship's) `error` and `warning`, and its total; the key column of
  `resolve`, `fetch` and `sbom export`; a refusal's `stowage:` prefix and its `to go on:` hint.

It is plain, byte for byte the text below and on each command's page, whenever any of these holds:

- the stream is not a terminal (a pipe, a file, a program reading it) — each stream is judged on
  its own, so `stowage plan 2>log` styles its table and leaves the log plain;
- `--json`, `--sarif` or `--accessible` is given;
- `ACCESSIBLE` is set to a non-empty value, or `TERM=dumb` (accessible mode, as for the prompts);
- `NO_COLOR` is set, to any value, even empty ([no-color.org](https://no-color.org)).

`<short>-stow`, on every shape, styles the same way, standard error (its run log) and standard
output each judged on its own:

- the run log of every verb (install, `upgrade`, `rollback`, `reset-db`, `backup`, `restore`,
  `network`, the `k8s` and VM verbs): a line's leading `warning:`, `error:` and `note:` in colour,
  a tool's prefix (`helm:`, `kubectl:`, `tuning:`) dimmed, the verb a step starts with
  (`pulling`, `starting`, `restoring`…) in bold; the rest of each line is never changed. A VM's
  or a Docker host's job (an upgrade, a backup, a restore), followed from its log, gets the same
  styles on its indented lines;
- a spinner on standard error while it waits: each image pull, helm's install, upgrade,
  rollback and uninstall (`--wait`), the provision Job on Kubernetes, the VM's first install
  waiting for the release's images, and each job a VM's or a Docker host's daemon runs while it
  is followed, `audit` while it reads and scans the SBOMs, `sbom export`, `updates` (every shape)
  while it reads the registry, and a wait for a lock another run holds (an import into the same
  mirror, a Docker host's backup or restore) after its line. What the tool or the job prints
  meanwhile, and what the registry client logs (a download's resume), is printed a whole line at
  a time above the spinner. On a terminal, a tool the installer waits for writes to a pipe, not
  to the terminal itself;
- a download from the registry (`vm create`'s disk, `vm seed`'s) is a progress bar with its bytes
  on the last line, in place of `vm create`'s `  N% of M MiB` lines; a line logged meanwhile is
  printed above it;
- `audit`'s verdict, each module's state and every count in its severity's colour, `audit
  --all`'s severities likewise, each block's advisory table, as `stowage audit`; `sbom export`'s key column;
- tables with a header: `ps` (every shape: service, state and health, image; on Docker read from
  Compose's JSON in place of Compose's own table) and `tune`'s report (state, setting, value),
  the states coloured; `down:` in colour;
- `updates`: `no upgrade` in bold, the release an upgrade installs in colour; `kit check`'s
  verdict (`proven`, `unknown`, `not proven`) in colour, `kit create`'s keys and code styled; a
  byo certificate's line in `status` and its warning.

Every question `<short>-stow` asks is a huh form on a terminal, plain numbered lines in
accessible mode. Without a terminal, or with `--no-input`, nothing is asked: flags, `--answers`
and `--yes` give what a question would, a default is taken where there is one, and a
confirmation or a value with none refuses, naming the flag (or the pipe) that gives it.

A plain table is columns two spaces apart; a plain wait prints nothing. A program reads `--json`,
never the text; the text it may still read (a script's `grep`) is the plain text.

## Exit status

- **Exit status** of every `<short>-stow` run: `0` done, or nothing to do; `3` refused — a rule
  said no before anything changed, the error on standard error naming what to do; `1` failed;
  `2` stays `kit check`'s "unknown"; an installer this one runs for it (`upgrade --version`, a
  later revision's `upgrade`) passes its own status on. Run from the bootstrap script, a verb that chooses a release fails
  (`1`) when its channel's latest release comes after the one the script carries (under `--json`
  or `--sarif`, a warning on standard error, the verb run and its output unchanged); a program that
  runs a release it pinned sets `STOWAGE_PINNED` (any value) in the script's environment, so it
  runs that release whatever the channel's pointer ([installer](installer.md), "A bootstrap script
  older than its channel"). A check that says no once the run
  changed the install (a restore splitting the volumes as an upgrade starts the new release) is
  a failure (`1`), as is a rollback whose start fails after the files went back, and `tune
  --apply`'s start of the stack after its consent: the install changed. A kept installer that cannot be read, whose manifest this installer cannot decode, or whose
  probe gives no answer (it timed out, did not start, or exited otherwise than 1) fails (`1`);
  one that carries another release, or carries none, or exits 1 on reading its own, is refused. The refusals (each exits 3): a
  release needing a feature this installer lacks ([A release's needs](#a-releases-needs)); the
  directory holds no install (`upgrade`, `rollback`, `uninstall`, `status`, `secrets export`), or another project's install, or one whose `.env` does not name its Compose project (`COMPOSE_PROJECT_NAME` missing, empty, or set twice to different names), or one kept by another installer name; another
  lifecycle run holds the install's lock, or a hook's or a check's container an earlier run left
  is there (a refused first install may leave the directory it made, empty but for its lock
  file, `.stowage.lock`, which the next install takes); a restore left the volumes
  half restored; a directory with another project's `compose.yaml`, or that became an install
  meanwhile; a re-run given `--secrets`, or a first-install-only setting (`--address`,
  `--registry`, `--registry-ca`); `--secrets` with `--given` or `--kit`; a re-run by the
  installer of another release than the one installed; `secrets rotate` of a key the release does not
  rotate on the shape (`describe`'s `rotate` `none`), a pass that key does not take, or a pass out
  of order (the fix names the pass to run first), and its one
  pass with no terminal to confirm it and without `--yes`, or with `--no-input` and without
  `--yes`, `--stage` with `--finish`, and `--yes`, `--no-input` or `--accessible` on a key with no
  one pass; `secrets set` of a key without `settable: true`, or a value it cannot record (empty,
  over 4096 bytes, a quote or a line break), or with no terminal to ask it on and nothing piped;
  `secrets show` to no terminal; `secrets export` without `--recipient`, or with one that is not an age public key; `backup run --output` with no
  recipient given or set, `backup export` of a backup the host does not keep; `backup remove` of a name that is no backup of the project or is not there, of the last backup without `--last`, with neither a terminal nor `--yes`, or while an export streams it; `backup run` while the install awaits its data (made again by `--secrets`, not restored); `restore` of a backup not of the project,
  not taken from the release installed or of a profile leaving rows out, a release confirmed that
  is not the one installed, an identity that is not one, and `restore --input` of an archive
  that is not exactly one whole backup of the release installed, or of a dump recorded from a later
  release or another schema baseline; an `upgrade` whose backup recipients do not read; a required input missing, or a value its
  input refuses; ports in use, a front port that is an L4 route's, an L4 route bound to an
  address the host does not have, an existing `tls/`, and `--ports`/`--address` or
  `--http-port`/`--https-port` in the wrong TLS mode; an operator's "no" at a prompt (`aborted`);
  on `upgrade`: an older release, another front, TLS mode or a route the install cannot keep or
  serve, `--ports` or a `--set`/`--answers` key it does not take, a recorded value set again, a
  recorded value the release cannot read, `--offline` on an install that pulls, `--given`/`--kit`,
  a stopped upgrade or rollback, a kept installer that is not the release installed, a schema
  baseline crossed (or `reset-db --new-baseline` confirmed for another release, or with nothing
  to wipe), a host without the cores the services ask, and an `--answers` file's `tls` section;
  on `upgrade --version`: `--offline`, an install made `--offline`, keys the install trusts that
  cannot be told, a yanked release, one no key the install trusts signed, a version or revision
  not published on the install's channel, and an older release; on `rollback`: no previous
  release, a kept release that is not one release, a run by another installer than the one kept,
  another schema baseline, a rollback barrier since or a newer schema the previous release does
  not read; on `uninstall`: a gateway record that does not read, no `--yes` without a terminal,
  and a timer or the network declarations that take root to remove. On Kubernetes: a release
  that exists (install) or does not (upgrade, rollback, `--version`), one helm is working on
  (`pending-*`), one not installed from this project's chart, an older release, another schema
  baseline, an unknown input (or a secret given as one), the pull account's password missing, Pod Security
  refusing `--unsafe-sysctls`, `--given` with `--version`, keys the release trusts this
  installer does not carry, a release without a chart, `--revision` under 1, no revision to roll
  back to, the schema refusing a rollback, and on `uninstall` a release not from this project's
  chart, nothing to uninstall (or only the Secrets kept for the data), claims `--data` must
  name, and no `--yes` without a terminal.
