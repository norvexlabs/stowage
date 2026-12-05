<p align="center">
  <img src="docs/img/logo.svg" alt="Stowage" width="300">
</p>

<p align="center">
  <b>Package a small container stack once. Ship it signed to your OCI registry.<br>
  Install, upgrade, roll back and recover it on a Docker host, a Kubernetes cluster or a
  self-updating VM appliance — with one installer and one set of verbs.</b>
</p>

<p align="center">
  <a href="LICENSE"><img alt="Licence: Apache 2.0" src="https://img.shields.io/badge/licence-Apache%202.0-7571F9"></a>
  <a href="CHANGELOG.md"><img alt="Status: pre-1.0" src="https://img.shields.io/badge/status-pre--1.0-F780E2"></a>
  <img alt="Shapes: Docker, Kubernetes, Kairos VM" src="https://img.shields.io/badge/shapes-Docker%20%C2%B7%20Kubernetes%20%C2%B7%20Kairos%20VM-02BF87">
  <a href="#packed-with-stowage"><img alt="packed with Stowage" src="docs/img/packed-with-stowage.svg" height="20"></a>
</p>

<p align="center">
  <img src="docs/img/install.gif" alt="The installer of examples/minimal: install directory, how the front serves, the administrator email, the review screen, then the stack up and its portal URL" width="820">
  <br><sub>An operator installs <a href="examples/minimal">examples/minimal</a>: one bootstrap
  script, a form, a review screen, a running stack. Recorded with
  <a href="docs/demo/">docs/demo</a>.</sub>
</p>

Stowage is for the team that ships a product — typically one Postgres, a backend or two and a
web frontend behind TLS — to *other people's* infrastructure: a customer's server, their cluster,
their hypervisor, sometimes a site without internet. You describe the stack once, in a
`stowage.yaml` beside your compose file. Stowage turns it into signed, versioned releases in one
registry, and gives each operator an installer that asks a few questions, starts the stack fully
configured and keeps managing it afterwards.

Licence: Apache 2.0 · Design: [docs/DESIGN.md](docs/DESIGN.md) · Release notes:
[CHANGELOG.md](CHANGELOG.md) · Status: pre-1.0, [see below](#status).

<!-- stack:begin: this block and docs/img/stack.svg are the same in the four projects' READMEs -->
## The stack, end to end

<p align="center">
  <img src="docs/img/stack.svg" alt="Four layers: Stowage ships a signed release to one OCI registry and its installer runs every operation on the target; the OpenTofu provider fetches that installer, checks its signature and runs it over SSH; terraform-stowage-vm makes one VM on one cloud with the provider's seed and install; stowage-deploy runs a stack of such OpenTofu roots and the operations outside OpenTofu through the same installer" width="960">
</p>

Four projects, one layer each. Every operation on a target is a run of the release's installer,
`<short>-stow`; the layers above it decide when and where, never how. Use only the layers you
need: an operator can run `<short>-stow` alone, and an OpenTofu root can use the provider alone.

| Layer | Project | Its job | What it hands on |
|---|---|---|---|
| 1. Package and operate | [Stowage](https://github.com/norvexlabs/stowage) | `stowage ship` builds a product's release, signs it and publishes it to one OCI registry. The release's installer, `<short>-stow`, installs it on a Docker host, a Kubernetes cluster or a Kairos VM, then runs every later operation there. Every rule about a release is Stowage's: the order of its versions, its signatures, its lifecycle. | the installer's [machine interface](https://github.com/norvexlabs/stowage/blob/main/docs/machine-interface.md): `describe`, `status`, `updates` and each verb's `--json`, the exit status, `vm seed --json`; `stowage resolve --json`; a product's OpenTofu roots, shipped in its release as a signed package that `stowage fetch` unpacks |
| 2. Declare | [terraform-provider-stowage](https://github.com/norvexlabs/terraform-provider-stowage) | Makes an install an OpenTofu resource beside the VM, cloud or cluster it runs on, inside a larger OpenTofu root. It fetches the installer, checks its signature, runs `<short>-stow` on the target (locally, or over SSH with the host key pinned) and reads its `--json`. | `stowage_vm_seed`, `stowage_docker_install`, `stowage_kubernetes_install`, `stowage_vm_install`, the kit resources, a data source per shape |
| 3. One box | [terraform-stowage-vm](https://github.com/norvexlabs/terraform-stowage-vm) | One release as one VM, a *box*, on one cloud (Scaleway, TrueNAS SCALE): the cloud's resources, the provider's seed and install, written once for every product. | the `box` output that stowage-deploy's root contract reads |
| 4. Stacks | [stowage-deploy](https://github.com/norvexlabs/stowage-deploy) | Runs a stack of products' OpenTofu roots from an operator's machine: in order, one root's outputs given to the next, state and credentials kept in its store. Runs what OpenTofu does not do (checks, backups, restores, handoff kits) over SSH, each a `<short>-stow` verb. | deployments an operator creates, upgrades, backs up, restores and removes |

| Stage | Layer | What happens |
|---|---|---|
| **Publish** | Stowage | `stowage lint`, then `stowage ship`: what changed is built, signed by digest and pushed; the channel moves. |
| **Pick a release** | Stowage | `stowage resolve` gives a version's installer by digest, its signature checked; `stowage fetch` unpacks its OpenTofu roots. |
| **Make the machine** | terraform-stowage-vm, or your own root | The cloud's provider makes the server from `stowage_vm_seed`'s disk and first-boot seed. |
| **Install** | provider | `stowage_*_install` fetches the installer by digest, checks it and runs `<short>-stow install`. |
| **Change, upgrade, roll back** | provider | An apply with new inputs or a new `version` re-runs the installer, or runs `upgrade` or `rollback`. |
| **A stack of products** | stowage-deploy | `create`, `upgrade`, `stop`, `start` and `remove` apply each unit's root in order. |
| **Day 2 outside OpenTofu** | stowage-deploy | `check`, `backup` and `restore` run `<short>-stow status`, `backup run --output -` and `restore --input -` over SSH. |
| **Remove** | provider, the cloud's provider | A Docker or Kubernetes install is uninstalled. A VM install is forgotten, and the VM is destroyed with its server. |

**One rule, one owner.** No layer re-implements a lower one: it calls it. When a layer needs
something a lower one decides, it reads it from that layer's interface: Stowage's machine
interface, the provider's resources, the module's `box`. If the interface lacks it, the lower
layer adds it first.
<!-- stack:end -->

## In thirty seconds

```bash
# The publisher: check the project, then build what changed, sign it and push it.
stowage -C notes lint
stowage -C notes ship

# The operator: fetch the installer, answer the form, get a running stack.
docker run --rm registry.example.com/notes/notes-installer > notes.sh
sh notes.sh

# Later, from the install, signed and reversible.
./notes/notes-stow upgrade --version 1.1.0
./notes/notes-stow rollback
```

## What it brings

- **One description, three deploy shapes.** The same images run under Docker Compose on one
  host, under Helm on Kubernetes (your chart, given the release's images by digest), and inside
  a Kairos VM appliance — an immutable OS image with A/B updates, built from your release and
  published as `qcow2`, `raw`, `ova`, `vhd` and `gce` disks.
- **The registry is the only way in.** Images, the chart, the OS bundle, the disks, the
  project's OpenTofu roots, the installer and a release manifest all live in one OCI registry under your prefix. Nothing
  reaches an operator any other way, and every install upgrades from there (or from a mirror).
- **Incremental, reproducible releases.** Every artifact has a content digest of exactly what
  can change it. `stowage ship` rebuilds only what changed, re-tags the rest, and re-running it
  publishes nothing new.
- **Signed end to end.** With a cosign key, every artifact is signed by digest before its tag
  moves. Installs carry your public keys and refuse an upgrade not signed by one of them.
- **An installer operators can run.** A terminal form with inline validation and a review
  screen — or, for automation, flags, environment variables or an answers file, with no
  terminal at all. It generates the secrets, puts a TLS front in place (ACME, Cloudflare DNS,
  your own certificate, a local CA, or plain loopback), runs your provision hook, and prints the
  portal URL.
- **Day-2 operations, not just day 1.** Re-running the installer reconfigures. `upgrade`,
  `rollback` (guarded by your schema's rollback barriers), `reset-db`, secret rotation without
  downtime, offline mirrors, and on the VM a health gate, encrypted backups and a host daemon.
- **Nothing project-specific in Stowage.** Everything that differs between projects — version
  scheme, changelog format, registry auth, health check, schema compatibility, backup — is a
  provider with built-in choices and a `command` escape hatch (JSON in, JSON out).

## A release's lifecycle, on one install

<p align="center">
  <img src="docs/img/lifecycle.svg" alt="The publisher describes the stack in stowage.yaml, checks it with lint and plan, and ships it signed to one OCI registry; operators install and manage it from there on a Docker host, a Kubernetes cluster or a Kairos VM, directly or through an offline site mirror" width="960">
</p>

| Stage | Who | What Stowage does |
|---|---|---|
| **Describe** | developer | `stowage.yaml` names the images, the compose file (the single service definition), the front's routes, the health check, the database, the volumes, the secrets to generate and the inputs to ask. `stowage lint` checks the whole project against the [contracts](docs/contracts.md) and names the `key` or `file:line` to fix; a warning the project weighed is accepted for a while in `lint.accept` ([publisher](docs/publisher.md)). |
| **Version** | developer | The version comes from your changelog, a file, a git tag or a command; a scheme (CalVer, SemVer, regex, command) validates and orders it. Stowage never compares versions as strings. `stowage.lock` pins the Stowage that publishes. |
| **Publish** | developer, CI | `stowage ship` builds what changed, pushes it by digest, signs it, builds the installer and the release manifest, then moves the channel's pointer. `verify`, `promote` (beta → stable without rebuilding), `yank`, `prune`, `releases`, `resolve` (a version to its installer's digest, signature checked, for a deploy tool), `fetch` (the release's OpenTofu roots, unpacked), `opentofu push` (a module that is no project, as the package `opentofu.modules` pins). `stowage hook install` ships each version bump on commit. |
| **Install** | operator | `docker run --rm <prefix>/<name>-installer:latest > <name>.sh` gets the bootstrap script, which carries the installer, `<short>-stow`; then `sh <name>.sh` on Docker; `sh <name>.sh k8s install` on Kubernetes; for a VM, `sh <name>.sh vm seed --json` gives an OpenTofu root (the `norvexlabs/stowage` provider's examples: TrueNAS; libvirt, Proxmox VE, vSphere, AWS, Google Cloud, Azure and Scaleway as previews) the disk, the seed and the NICs to create it with, or `sh <name>.sh vm create` writes the disk and seed (ISO or cloud user-data) and prints the steps by hand; Stowage keeps no state of the VM. Inputs asked once, secrets generated once, provision hook run, portal URL printed. |
| **Operate** | operator | `status`, a re-run to change inputs, ports or the TLS mode (the changes logged, the previous values kept), `provision`, `secrets rotate` (stage, swap, finish: the old value accepted meanwhile; a `replace: true` one in one pass, confirmed first, on Docker and the VM), `secrets set` (a chosen value for a `settable` secret), `secrets show` (a `settable` secret's value, on a terminal), `secrets export` (age-encrypted, to rebuild a machine), `reset-db`. |
| **Upgrade** | operator | `upgrade --version V` fetches that release's installer, checks its signature against the keys the install trusts and brings the stack up on the new images (under a `command` version scheme, which no installer runs, another version needs `--unordered`, as does the VM's `reset-db --new-baseline --version`: [installer](docs/installer.md), [VM](docs/vm.md)) — on Docker after a `pg_dump` snapshot, on Kubernetes through Helm. `updates` says which release the channel offers after the one the install runs, signed by a key it trusts, with its changelog (or that there is none) — on Docker, on Kubernetes (`k8s updates`) and on the VM, where `upgrade` reboots into the new OS. |
| **Roll back** | operator | `rollback` returns to the previous release — unless a migration since then is a rollback barrier your schema-compat provider reports, in which case it refuses and names it. On the VM the health gate does it alone: an upgraded boot that is not healthy in time falls back to the previous system. |
| **Recover** | operator | On the VM: scheduled and pre-upgrade backups (`pg_dump` and the volumes the project lists, or those volumes alone for a project without a database, encrypted to age keys, uploaded with rclone to any rclone remote, or kept on the host), backups pulled over SSH by a tool of your own with no storage credential on the host (`backup run --output`, `backup export`, given back with `restore --input`; on Docker too), `restore` into a side database swapped in once loaded whole, and a disaster recovery from exported secrets. |
| **Disconnected sites** | operator | `mirror export` carries a release, signatures included, as one file; `mirror import` checks its signatures with the keys `<short>-stow` trusts, then loads it into a local registry; installs and upgrades then read the mirror (`--registry`, `--registry-ca`). |

### What each shape gets

| | Docker | Kubernetes | Kairos VM |
|---|---|---|---|
| Install with the terminal form or an answers file | ✓ | ✓ | ✓ (`vm create`, first boot) |
| TLS front (Caddy) built in | ✓ | — (your chart's ingress) | ✓ |
| Signed `upgrade` / `rollback` | ✓ | ✓ (Helm) | ✓ (A/B reboot) |
| Rollback refused past a schema barrier | ✓ | ✓ (`shapes.kubernetes.schema`) | ✓ |
| `reset-db`, `secrets rotate` (three passes) | ✓ | ✓ | ✓ |
| `secrets rotate` (one pass) | ✓ | — | ✓ |
| `secrets set` | ✓ | — | ✓ |
| `secrets show` | ✓ | ✓ | ✓ |
| `secrets export`, `install --secrets` | ✓ | ✓ | ✓ |
| Install from a mirror | ✓ | ✓ | ✓ |
| A failed upgrade undone on its own | — | ✓ (Helm `--wait`, rolled back when not ready) | ✓ (health gate) |
| Scheduled encrypted backups, `restore` | ✓ (systemd timer) | — | ✓ |
| Disk-pressure hook | ✓ (systemd timer) | — | ✓ |
| Host daemon, firewall, network change with auto-revert | — | — | ✓ |

### What it is not

- **Not a platform.** One install is one host (Docker, VM) or one Helm release. Stowage
  orchestrates nothing across hosts.
- **Not a chart generator.** On Kubernetes you bring your own chart; Stowage packages it and
  hands it the release's images, secrets and pull account.
- **Postgres only** for the database-aware features (snapshots, `reset-db`, schema barriers,
  backups) in this version.
- **Pre-1.0.** Released and used, but the first version targets parity with an existing
  production deployment of this kind on its three shapes; the spec format is `stowage/v1`, and
  until 1.0 a release may move or rename a key without an alias ([CHANGELOG.md](CHANGELOG.md)
  says which).

## Quick start

The full walk-through, from an empty directory to a release on every shape, is
[docs/guide.md](docs/guide.md). The shortest path, for a project like
[examples/minimal](examples/minimal/):

**Publish.** A project is a directory holding `stowage.yaml` beside its compose file. Pin the
Stowage that publishes, check, see what would be built, then build, sign and push:

```bash
stowage -C notes lock          # writes stowage.lock: commit it
stowage -C notes lint          # fix every error; warnings do not block
stowage -C notes plan          # the build graph and what a ship would build
stowage -C notes ship          # build what changed, push by digest, sign, move the channel's pointer
stowage -C notes verify        # the published release and its signatures
```

**Install on Docker.** The installer image prints a bootstrap script that carries the installer,
`<short>-stow`, and the release:

```bash
docker run --rm registry.example.com/notes/notes-installer:latest > notes.sh
sh notes.sh                                   # the form: TLS mode, domains, inputs, a review
sh notes.sh --no-input --tls internal \
   --domains app=notes.lan,api=api.notes.lan --set ADMIN_EMAIL=ops@example.com   # the same, unattended
./notes/notes-stow status
./notes/notes-stow updates          # the release the channel offers after this one
./notes/notes-stow upgrade --version 1.1.0
./notes/notes-stow rollback
```

**Install on Kubernetes** (a project with the `kubernetes` shape and its chart): `sh notes.sh k8s
install`, with the operator's `helm` (≥ 3.14) and `kubectl` on the current context.

**Create a VM** (a project with the `kairos` shape): `sh notes.sh vm seed --json --platform truenas
…` gives an OpenTofu root (copied from the `norvexlabs/stowage` provider's examples) the release's
disk, the seed of its first boot, its NICs, size and firewall; `vm create` writes the disk and seed
as files and prints the steps by hand; bare metal boots its own installer, the seed written into the ISO, from a stick or a BMC's virtual media (`--platform
metal`) or from the network with iPXE (`--platform metal-ipxe --base-url https://…`). On the VM (as root or the `admin` group), `notes-stow
status`, `updates`, `upgrade`.

## Packed with Stowage

A project that ships with Stowage can say so in its README:
[![packed with Stowage](docs/img/packed-with-stowage.svg)](https://github.com/norvexlabs/stowage)

```markdown
[![packed with Stowage](https://raw.githubusercontent.com/norvexlabs/stowage/main/docs/img/packed-with-stowage.svg)](https://github.com/norvexlabs/stowage)
```

The logo ([`docs/img/logo.svg`](docs/img/logo.svg), the mark alone
[`docs/img/mark.svg`](docs/img/mark.svg), a square icon [`docs/img/icon.svg`](docs/img/icon.svg) /
[`icon-512.png`](docs/img/icon-512.png), the repository's social preview
[`social-preview.png`](docs/img/social-preview.png)) uses the installer's colours: indigo `#7571F9`,
fuchsia `#F780E2`, green `#02BF87`. Use them to point at Stowage, not as your own product's logo.

## Status

The publisher and the three installers are built and run end to end in the test suites, against
a real registry, the local Docker engine, a kind cluster and a VM on TrueNAS
([DESIGN § 11](docs/DESIGN.md#11-phases) lists the phases). What is not built yet:

| Part | Not built yet |
|---|---|
| Publisher | registering the cloud images on AWS, Azure and Scaleway: written, run on Google Cloud only |
| Installer, every shape | `upgrade --reset-db` (an upgrade across a schema baseline in one run: [TODO.md](TODO.md)) |

Everything the next section lists is built.

## The commands at a glance

Every command, verb and flag is described in the reference page each line links.

**`stowage`, the publisher** ([docs/publisher.md](docs/publisher.md)):

| Command | What it does |
|---|---|
| `lint [--json]` | checks the project against [the contracts](docs/contracts.md); exit 1 on any error |
| `project-version`, `changelog` | the version the project declares; the changelog between two versions |
| `plan` | the build graph and each node's inputs digest: what a ship would build |
| `lock [--update]` | pins this Stowage in `stowage.lock` |
| `ship` | builds what changed, pushes it by digest, signs it, audits it (a project that signs), moves the channel's pointer; `--disks` the VM's disks |
| `verify`, `releases` | a published release and its signatures; the releases of a channel |
| `resolve <prefix>/<name>-installer <version> --key FILE` | a version to its installer's digest, its signature checked against the keys given; no project, no install |
| `fetch <prefix>/<name>-installer <version> opentofu DIR --key FILE` | a release's OpenTofu package (the project's roots, `opentofu` in the spec) unpacked into `DIR`, the release's signature checked; no project, no install |
| `opentofu push DIR <host>/<repository>:<tag>` | a directory that is no project (an OpenTofu module's repository) pushed as the OpenTofu module package `opentofu.modules` pins; prints its reference by digest |
| `audit`, `sbom export` | a release's SBOMs scanned; the SBOMs, verified, as files |
| `promote`, `yank`, `prune` | re-tag a release onto another channel; withdraw one; drop old ones |
| `hook install`, `hook post-commit` | ship each version bump on commit |
| `--test-registry PREFIX …` | a test release under another prefix |

**`<short>-stow`, the installer.** One binary, carried by the bootstrap script, for every shape:

| Shape | Verbs | Reference |
|---|---|---|
| Docker | install and re-run, `status`, `describe`, `ps`, `logs`, `restart`/`stop`/`start`, `exec`, `schema`, `provision`, `updates`, `upgrade` (`--version`), `rollback`, `reset-db`, `uninstall`, `secrets export`/`rotate`/`set`/`show`, `backup`, `restore`, `disk-check`, `tune`, `registry-login`, `script`, `audit`, `sbom export` | [docs/installer.md](docs/installer.md), [docs/host.md](docs/host.md), [docs/tuning.md](docs/tuning.md) |
| Kubernetes | `k8s install`, `status`, `updates`, `upgrade` (`--version`), `rollback`, `reset-db`, `uninstall`, `provision`, `secrets export`/`rotate`/`show`, `tune` | [docs/kubernetes.md](docs/kubernetes.md) |
| Creating a VM | `vm seed`, `vm create`, `vm host-key`, `vm truenas` (`import-image`, `seed`, `stop`: the TrueNAS steps an OpenTofu root runs) | [docs/vm-create.md](docs/vm-create.md) |
| On the Kairos VM | `install`, `status`, `describe`, `health`, `events`, `ps`, `logs`, `restart`/`stop`/`start`, `exec`, `provision`, `updates`, `upgrade`, `rollback`, `reset-db`, `network`, `ssh-allow`, `backup`, `restore`, `secrets export`/`rotate`/`set`/`show`, `host-key`, `registry-login`, `tune`, `reboot`, `shutdown` | [docs/vm.md](docs/vm.md) |
| Every shape | `kit create`/`check` (`k8s kit`, `vm kit`), `mirror export`/`import` | [docs/kits.md](docs/kits.md), [docs/mirror.md](docs/mirror.md) |

**For programs**: `describe --json`, `status --json` and `--json` on every verb that changes an
install print one JSON object with a `format` number; a refusal exits `3`, a failure `1`.
`kit create --json` issues a kit as one JSON object, its request read from `--request`
([docs/kits.md](docs/kits.md)). `stowage resolve --json` gives a version's installer by digest,
its signature checked, from the registry alone; `stowage fetch --json` unpacks its OpenTofu package. See
[docs/machine-interface.md](docs/machine-interface.md).

## Documentation

| Page | What it holds |
|---|---|
| [docs/guide.md](docs/guide.md) | packaging an application step by step, and stacks that are not only HTTP |
| [docs/publisher.md](docs/publisher.md) | the publisher: the loop, `ship`, the audit gate, test releases, the hook, the registry layout, disks, the OpenTofu package, signing, verification, SBOMs, `resolve` and `fetch` |
| [docs/contracts.md](docs/contracts.md) | every rule `lint` enforces, and the contract of each provider and hook |
| [docs/spec.md](docs/spec.md) | every key of `stowage.yaml` |
| [docs/installer.md](docs/installer.md) | the installer on a Docker host: install, re-run, the front and TLS, upgrade, rollback, secrets, backups, uninstall |
| [docs/host.md](docs/host.md) | what a service asks of the host (`services`): memory shares, whole cores, its nftables table, an address of its own, an upgrade that overlaps |
| [docs/tuning.md](docs/tuning.md) | the host's network tuning (`tune`) |
| [docs/kubernetes.md](docs/kubernetes.md) | the installer on Kubernetes (`k8s`) |
| [docs/kits.md](docs/kits.md) | handoff kits: what one install issues to another, sealed with a code |
| [docs/extensions.md](docs/extensions.md) | extensions: an optional component that is a project of its own, its endpoint taken as an input |
| [docs/mirror.md](docs/mirror.md) | sites without internet: `mirror export` and `import` |
| [docs/vm-create.md](docs/vm-create.md) | creating a VM: `vm seed` for an OpenTofu root, `vm create` by hand, the platforms, the verbs over SSH, the TrueNAS steps |
| [docs/vm.md](docs/vm.md) | the installer on the Kairos VM: the boot, the host daemon and its verbs, backups, the network, the app socket, the API |
| [docs/machine-interface.md](docs/machine-interface.md) | what programs read: `describe --json`, `status --json`, the Result object, exit statuses |
| [docs/testing.md](docs/testing.md) | building and testing Stowage: what each suite proves and needs, releases |
| [docs/DESIGN.md](docs/DESIGN.md) | the design, for contributors: format, versioning, build graph, registry, lifecycle, decisions |
| [CHANGELOG.md](CHANGELOG.md) | Stowage's releases |

## Repository map

```
cmd/stowage/          entry point (version stamped at build)
cmd/stowage-install/  the installer / <short>-stow: reads the release appended to itself
internal/cli/         commands, flags, output; no logic
internal/spec/        stowage.yaml types, strict decoding, the Provider shape
internal/lint/        every lint rule + compose parsing
internal/version/     version sources (also at a git commit), schemes, channel tags, chart version mapping
internal/changelog/   changelog providers, ranges between versions
internal/digest/      content-addressed inputs digests (.dockerignore-aware)
internal/dockerfile/  a Dockerfile's ARGs and FROM stages (BuildKit's parser)
internal/graph/       the release build graph
internal/tofupkg/     the OpenTofu package: its files, its roots' lock files checked, the zip, vendored modules, unpacking
internal/registry/    OCI registry client (go-containerregistry), credentials, CAs, artifacts, manifests, OCI layout archives
internal/helm/        the chart: load (.helmignore), check, package with the release's values
internal/release/     the release manifest format
internal/publish/     ship, verify, promote, yank, prune, releases; the Docker image builder; the OS bundle and disks; the OpenTofu package
internal/kairos/      the OS bundle's recipe (Dockerfile, files) and the disk image builder
internal/command/     the `command` provider contract
internal/sigverify/   signature checks of sigstore bundles, in-process (the publisher's verify, every install)
internal/front/       the recipe of the Caddy TLS front image (Caddy built with patched modules, curl removed), built by ship
internal/providers/   runtime-side provider configs (auth, signing, health, schema, provision, backup)
internal/backup/      the recipe of the VM's backup runner (rclone built from its source, on Alpine), built by ship
internal/chown/       the recipe of the volume helper (busybox, pinned by digest), built by ship
internal/sbom/        SBOMs (syft) and scans (grype); the audit report, the gate's policy and allowlist; the recipe of the scanner a release carries, built by ship
internal/lock/        stowage.lock
internal/flock/       advisory file locks that wait while a context lasts (the scanner's cache, the host's disk builds)
internal/hook/        the post-commit hook: release detection, lock, detached ship
internal/gitcmd/      git run without git's per-hook variables
internal/installerbin/ the installer executables, one per platform, embedded compressed in stowage
internal/kit/         the handoff kit: sealed with a code (age scrypt, armored), opened, strictly decoded, checked
internal/payload/     the release an installer carries; the bootstrap shell script
internal/install/     the installer: the Docker shape (install, re-run, status, provision, the front),
                      the Kubernetes one (k8s), the Kairos VM's (vm seed and vm create, the cloud-config
                      and its seed, the TrueNAS steps, boot, the host daemon, its verbs) and
                      mirror export / import
internal/cloud/       the cloud images' registration: each cloud's settings and its built-in OpenTofu module (tofu/<cloud>), applied once per image
internal/truenas/     TrueNAS's API: the disk image into a zvol, the seed upload, a VM's stop (vm truenas)
internal/testutil/    test helpers
examples/             minimal (the phase-1 smoke target), full (every spec key), stateless (no database, nothing built, no front)
test/                 end-to-end scripts (make e2e, make e2e-docker, make e2e-full, make e2e-stateless, make e2e-k8s, make e2e-full-k8s, make e2e-kairos, make e2e-vm, make e2e-full-vm), the commit gate's suite selection (gate.sh), the git hooks' test (hooks.sh), the kernel's proof of a Docker host's input table (nft-input.sh), the release workflow's reading of CHANGELOG.md and its test (release-notes.sh, release.sh), their shared helpers (lib.sh), the VM helpers (vm.sh), the bare-metal machine a TrueNAS VM plays for e2e-full-vm (metal-truenas, an OpenTofu module, and the iPXE its netbooted machine boots, metal-truenas/ipxe), Stowage's own release gate (selfaudit, with audit-allow.yaml at the root), their pinned images (pins.sh) and the sweep of earlier runs (sweep.sh)
docs/*.md             the reference pages, listed under Documentation above
docs/                 DESIGN.md; img/ (the logo, icon, social preview, badge, the stack and lifecycle diagrams, installer recording); demo/ (how that recording is made)
```

## Building and testing Stowage

Every target runs in Docker (`golang:<GO_VERSION>`); the host needs no Go toolchain. What each
suite proves, what it needs on the host and how releases are cut: [docs/testing.md](docs/testing.md).

```bash
make check        # gofmt, go vet, staticcheck, govulncheck, go test -race — in a container
make build        # ./bin/stowage, static; built only after the checks stage passed
make test         # fast loop: unit tests without the race detector
make self-audit   # Stowage's own release gate: its images and binaries scanned with the pinned grype
make image        # stowage:<version> runtime image (distroless)
make gate         # the commit gate: check, build, lint, then the end-to-end suites the change can affect
make gate-plan    # the suites `make gate` would run, each with the path that needs it
make e2e          # the publisher against zot: ship, verify, promote, yank, prune, audit
make smoke-install                 # the installer on the local Docker engine
make e2e-docker   make e2e-full   make e2e-stateless   # the lifecycle on Docker
make e2e-k8s      make e2e-full-k8s                    # the lifecycle on a kind cluster
make e2e-kairos                                        # the OS bundle and disks built for real
STOWAGE_VM_ENV=<file> make e2e-vm                      # a real VM on TrueNAS, its whole lifecycle
STOWAGE_VM_ENV=<file> make e2e-full-vm                 # examples/full on a TrueNAS VM playing bare metal
```

Contributing: the project's rules and commit gates are in [CLAUDE.md](CLAUDE.md).
