# The installer (Docker shape)

[README](../README.md) · [Documentation index](../README.md#documentation)

What an operator runs: `docker run --rm <prefix>/<name>-installer:latest > <name>.sh && sh
<name>.sh` (or `… | sh -s -- <flags>`). The script is POSIX `sh` and needs `base64`. It carries the
`<short>-stow` binary, which carries the release (manifest, compose file, runtime spec, trusted keys,
pull account), so an install needs nothing else. The script unpacks `<short>-stow` into the first
private directory where a program may run: the current directory, then the user's cache, then
`$TMPDIR`. It runs it there and removes it afterwards. `<short>-stow script` prints that script
again, to copy an installer to another host.

An install runs on a linux/amd64 host. The installer image holds one `<short>-stow` per platform
(see [the installer image](publisher.md) in the publisher's registry layout), and `docker run`
takes the Docker host's own: on another platform (an arm64 host gets the linux/arm64 one) every
verb but `script`, `describe`, `k8s`, `vm` and `mirror` — the ones an operator's machine runs —
refuses (exit 3) with `this installer is the <platform> build: <name> installs on linux/amd64
hosts alone (its images are built for it); …`, naming the fix: on a linux/amd64 host, `docker run
--rm --platform linux/amd64 <prefix>/<name>-installer:<tag> > <name>.sh`. Under `--json` the
refusal is the verb's Result.

**A bootstrap script older than its channel refuses to choose a release.** Run from the bootstrap
script, each verb that chooses a release — the install (the root command, `k8s install`, `vm
create`, `vm seed`), `upgrade` and `k8s upgrade`, `reset-db --new-baseline` and `k8s reset-db
--new-baseline` (which install the script's release), `describe`, `schema`, `tune` and `k8s
tune`, `audit`, `sbom export`, `mirror export` — first reads the latest release of the channel its release
came from: the channel's pointer,
signed by a key the release carries, in the registry `--registry` (or `--image-registry`, on
Kubernetes) names, else the one the install records — the Docker install in `--dir`
(`STOWAGE_REGISTRY`), the Kubernetes release's values for `k8s upgrade` and `k8s tune`; a mirror's
when it was made from one — else the release's own; read with the release's pull account, else the Docker client's
login (a registry that needs another login, `--registry-login-file`'s or a pull Secret's, is a
check that cannot be made, below). When that release comes after the one the script carries
(a later version, or a later revision of the same one, by the release's version scheme) and was
published with an installer, the verb fails (exit 1) with `this installer carries <name> <version>
(revision N), and the channel <channel>'s latest release is <version> (revision M): fetch its
installer, ``docker run --rm --pull always <prefix>/<name>-installer:<tag> > <name>.sh``, and run
that one; ``[sudo] env STOWAGE_PINNED=1 sh <name>.sh <arguments>`` runs this one anyway` — the image
is `:<the release's tag>` (its revision in it past the first: `{v}-r2` in the channel's tag
template) when that tag holds the release's installer, else `@<the installer's digest>` (a mirror
may hold it by digest alone); never `:latest`, which a later release moves. A script saved from an earlier run, or an installer image Docker kept without `--pull
always`, is caught so. Under `--json` or `--sarif` the same text is a warning on standard error
(`warning: this installer carries …`) and the verb runs: its output stays the machine
interface's. It runs anyway:

- a verb that acts on the release an install runs, rather than choose one: `status`, `provision`,
  `rollback`, `reset-db`, `secrets`, `kit`, `updates`, `uninstall`, the other `k8s` and `vm` verbs,
  and `k8s upgrade` given `--values`, `--given`, `--kit`, `--unsafe-sysctls`,
  `--registry-login-file`, `--image-pull-login` or `--image-registry` with another value than
  its default and, for the last and `--unsafe-sysctls`, than the release has, or `--set`,
  `--set-file` or `--answers` where the cluster runs the script's own release (a change to the
  running release; see [Kubernetes](kubernetes.md) for its refusal to move the release too). On Kubernetes
  such a verb takes the installer of the release the cluster runs, revision included; given
  another, it refuses (exit 3) naming it, and the command that fetches it by the digest the release
  records: `the installer of <version> (revision N), ``docker run --rm
  <prefix>/<name>-installer@sha256:… > <name>.sh`` ` (from `--image-registry` when given, else the
  release's registry);
- a verb given `--version` (`upgrade --version`, `audit --version`, `updates --version`, …);
- `--offline`, which reads no registry;
- when the check cannot be made (the registry unreachable, the pointer unread, yanked or not
  signed by a key the release carries, or two versions of a `command` scheme, which the installer
  does not run to order them): one line, `warning: could not check <prefix> for a later
  installer of <name> than this one (<version>, revision N): <reason>; ``[sudo] env STOWAGE_PINNED=1
  sh <name>.sh <arguments>`` skips the check`, on standard error, at most 20 s after it starts;
- when the environment sets `STOWAGE_PINNED` to any value: the caller chose this release on
  purpose (a tool that runs a release it pinned by digest, as the OpenTofu provider does).

The script tells the installer it extracted that it was started so: it sets `STOWAGE_BOOTSTRAP` to
that file's path, which the installer checks is its own, then removes from its environment. An
install's kept `<dir>/<short>-stow`, the VM's own installer and the installer a verb fetches never
check: each runs the release it carries by design.

```bash
<short>-stow --version   # (-v) `<short>-stow version <version> (revision N), stowage <Stowage version>`: the release it carries and the Stowage that built it (`, stowage …` left out when its manifest records none)
<short>-stow [--dir D] [--registry PREFIX] [--registry-ca FILE] [--offline] [--dry-run] # install / finish setup
          [--set KEY=VALUE]… [--set-file KEY=PATH]… [--answers FILE] [--no-input] [--accessible] [--no-provision]
          [--given FILE|- | --kit FILE|- [--kit-code-file FILE]]           # what another install gives
          [--ports route=port,…] [--address 127.x.x.x|::1]                 # loopback mode
          [--tls acme|dns-cloudflare|byo|internal] [--domains route=host,…] # TLS mode
          [--cert FILE --key FILE [--ca FILE]] [--http-port N] [--https-port N]
          [--client-ca FILE|none]                                          # routes with client_auth
          [--acme-ca URL|none [--acme-ca-root FILE|none]]                  # acme, dns-cloudflare: another ACME CA
          [--ipv6[=false]]                                                 # IPv6 on the stack's network
          [--tune-profile default|network|release]                         # over the release's tune.profile
          [--interface ROLE=NIC]…                                          # this host's NIC of a host.interfaces role
          [--secrets FILE|-]                                               # a machine made again
          [--registry-login-file FILE|-]                                   # this install's own registry login
          [--json]                                                         # the result as one object, for a program
<short>-stow status [--json [--values]] [--dir D]                         # --json: one object, for a program; --values adds the recorded values
<short>-stow describe [--json]                                           # what the release offers, read with no install
<short>-stow ps [--json] [--dir D]                                       # the stack's services, state and health
<short>-stow logs SERVICE [--tail N] [--follow|-f] [--dir D]             # 1 to 5000 lines, default 200
<short>-stow restart|stop|start SERVICE [--dir D]
<short>-stow exec [--stdin] SERVICE [--dir D] -- COMMAND [ARG…]          # in the running container; its exit status
<short>-stow schema [--after N] [--json] [--dir D]                        # the database's migration, the kept release's, the barriers after it
<short>-stow uninstall [--data] [--yes] [--no-input] [--accessible] [--dry-run] [--json] [--dir D]
<short>-stow registry-login FILE|-|--remove [--dir D]                     # record or remove this install's own registry login
<short>-stow secrets export --recipient AGE_KEY… [-o FILE|-] [--dir D]   # the secrets, encrypted
<short>-stow secrets rotate KEY [--stage | --finish] [--dir D]           # a secret with rotation: true
<short>-stow secrets rotate KEY [--yes] [--no-input] [--accessible] [--dir D]   # a secret with replace: true, in one pass, confirmed first
<short>-stow secrets set KEY [--accessible] [--dir D] < value            # a secret with settable: true; asked, unechoed, on a terminal
<short>-stow secrets show KEY [--dir D]                                   # a settable secret's value, printed on a terminal only
<short>-stow provision [--dir D] [--set KEY=VALUE]…                      # run the provision hook again; --set an input only it reads, or a value it returned or declares it returns
<short>-stow updates [--channel C] [--version V] [--json] [--dir D]     # the release upgrade --version would move to
<short>-stow upgrade [--dir D] [--set KEY=VALUE]… [--set-file KEY=PATH]… [--answers FILE] [--no-input] # the NEW release's installer
          [--ports route=port]… [--offline] [--dry-run] [--no-provision] [--accessible] [--json]
<short>-stow upgrade --version V [--dir D] [--set KEY=VALUE]… [--set-file KEY=PATH]… [--answers FILE] [--unordered] # fetches V's installer
          [--ports route=port]… [--no-input] [--accessible] [--dry-run] [--no-provision] [--json]
<short>-stow rollback [--dir D] [--offline] [--dry-run] [--json]         # the installer the install keeps
<short>-stow reset-db [--dir D] [--yes] [--no-input] [--accessible] [--dry-run] [--no-provision]
          [--new-baseline]                                               # the NEW release's installer, across a baseline
<short>-stow backup config|run|status|list|verify|export|remove [--dir D] [the VM's flags]   # a pg-age-rclone or volumes-age-rclone backup
<short>-stow restore OBJECT [--dir D] [--identity FILE|-] [--yes] [--accessible] [--unrecorded]
<short>-stow restore --input FILE|- --identity FILE [--dir D] [--yes] [--unrecorded]   # an archive backup export or backup run --output streamed out
<short>-stow restore --input FILE [--identity FILE] [--dir D] [--yes] [--unrecorded]   # the database alone, from a dump an upgrade took (snapshots/)
<short>-stow script                                                      # print the bootstrap script
<short>-stow tune [--check | --print] [--profile default|network]        # the host's network tuning
<short>-stow tune --apply | --revert [--profile default|network] [--yes] [--restart-docker] [--no-input] [--accessible]
<short>-stow mirror export [--channel C] [--version V [--revision N]] [--shapes S,…] [--output FILE] [--disks F,…|none]
<short>-stow mirror import FILE --to PREFIX [--registry-ca FILE] [--older]
<short>-stow audit [--version V [--channel C] [--revision N]] [--registry PREFIX [--registry-ca FILE]] [--db FILE] [--fail-on S|gate] [--os] [--all | --json | --sarif] [--offline] [--dir D]
<short>-stow sbom export DIR [--version V [--channel C] [--revision N]] [--registry PREFIX [--registry-ca FILE]] [--dir D]
```

- Without `--dir`, a verb acts on the install the running `<short>-stow` lives in when its own
  directory holds this project's install (the copy the install keeps, `<dir>/<short>-stow`, run
  from inside the install or from anywhere else: a re-run there, `./<short>-stow --set KEY=V`,
  changes that install and never makes a second one inside it); else on the install the current
  directory holds, when it is this project's (the generic installer — the bootstrap script's, a
  downloaded `<short>-stow` — run from inside an install acts on it, as with `--dir .`); else on
  `./<name>`. A record the installer wrote that does not read (damaged, unreadable) counts as an
  install there, so the verb refuses it naming why. The kept copy of one install run from inside
  another install of the project is refused (`<dir> holds an install of <name>, and this
  <short>-stow is <its dir>'s: without --dir the install meant is not known`, fix: `give the
  install with --dir: --dir . for this one, or run its own ./<short>-stow`). `--dir` given is always taken as it is; a verb without `--dir` (`k8s`, `mirror`, `vm`,
  `tune`, `script`) runs inside an install as anywhere.
- `audit` and `sbom export` run where `<short>-stow` runs — a Docker host, or an operator's own
  machine with Docker for an install on a VM or on Kubernetes: the VM runs neither, and an
  operator needs only the version it runs (`status`). They read the release this installer
  carries, or with `--version` version V's latest revision (or `--revision`'s) on `--channel`
  (default: the channel the install follows, else this installer's), found and checked as `upgrade --version`
  finds it; in a directory holding this project's install, the release it runs (without
  `--version`), from the registry it pulls from with the keys it trusts (with or without `--version`: an older installer never brings back a key a
  later release dropped), elsewhere from `--registry` (a mirror, `--registry-ca` its CA) or this
  installer's registry, with this installer's keys. A directory holding an install whose record
  does not read is refused (a `.env` the installer did not write is no install: see "What makes a
  directory an install" above). `audit` reads the SBOMs of every image and the installer — what
  a Docker host, a cluster and the operator's machine run — and leaves out the VM's OS (the OS
  bundle and its disks), which only a VM runs: its verdict says so when the release carries one
  and the registry read holds it (`the VM's OS (the OS bundle and its disks) is not audited here:
  `<short>-stow audit … --os` audits it`, the run's own command line; a mirror exported without the `kairos` shape holds none, and is silent,
  as is one that does not answer that question, logged: `whether <prefix> holds the VM's OS is not
  known (…): the audit does not say it left it out`).
  `audit --os` reads the VM's OS alone, the OS bundle and each disk (`disk-<format>`), with the
  same report (headed `<project> <version> (…), the VM's OS`); on a release without one it is
  refused, exit 3 (`--os: <project> <version> (revision N) carries no VM OS: its project ships
  no kairos shape`, fix `leave out --os: …`). `sbom export` writes every artifact's, the VM's OS
  included. Each SBOM is read as attested by a trusted key; an OS bundle
  or a disk a mirror (`--registry`, or the one the install pulls from) does not hold (exported
  without the `kairos` shape, or with `--disks` naming other formats) is left out, logged as `<artifact> <digest> is not in <prefix>
  (…): not read` — and `audit --os` on a mirror holding none of them is refused, exit 3 (`--os:
  <prefix> holds none of <release>'s VM OS (its export left the kairos shape out)`).
- `sbom export DIR` writes each artifact's SBOM, verified, as `DIR/<artifact>.spdx.json` (each
  image of the installer index but the linux/amd64 one, whose SBOM the index carries, as
  `DIR/installer/<os>-<arch>.spdx.json`, in a folder no image key can name), its VEX beside it as
  `DIR/<artifact>.openvex.json` (`DIR/installer/<os>-<arch>.openvex.json`), and `DIR/index.json`
  (`{project, version, revision, channel, tag, format: "spdx-2.3+json", artifacts: [{name,
  platform, digest, file, error, vex, vex_error}]}`, `platform` an installer image's alone, `file`
  and `vex` relative to `DIR`), for the operator's own tools (Dependency-Track, Trivy, grype): the
  standard path for a scanner or a dashboard of their own — `audit --json` is
  Stowage's own shape, `audit --sarif` the audit's findings as SARIF. The VEX (OpenVEX 0.2.0) restates the newest one a trusted key attested of
  the artifact (see "VEX" in [publisher](publisher.md)) for tools that match a statement to a
  package of the SBOM: a `not_affected` statement (`vulnerable_code_not_present`) per
  vulnerability (with its aliases) and Go package, its product the package's purl as the SBOM
  gives it, made when the attested VEX says the vulnerable code is not linked in every program the
  SBOM finds that package in and affected in none, under its name or an alias (as `audit`
  reads it), and nothing else, so `grype sbom:DIR/api.spdx.json --vex
  DIR/api.openvex.json` and `trivy sbom --vex DIR/api.openvex.json DIR/api.spdx.json` leave out the
  findings `audit` says are not affected (`make e2e-docker` proves it with grype). An artifact that carries no VEX, or whose VEX says
  nothing is not affected, has no file (no `vex`); one whose VEX does not read has `vex_error`. It
  prints each artifact, its digest, its file and its VEX file (or `(its VEX: <why>)`), and exits 1
  when one has no SBOM by a trusted key or a VEX that does not read (the others are written, the
  index naming why). `audit --help` and `sbom export --help` give examples.
- `audit` scans each SBOM with the release's own scanner, read by digest with the same registry
  client (the pull account, `--registry-ca`) and loaded into the local engine as
  `stowage.local/<8 hex>/<name>-audit:<16 hex>` (`docker load`; the first hex are the registry
  prefix's hash, the others the scanner's digest, so a scanner read from another registry is
  another image) and logged as `pulling <ref> as <local>`: the engine's own trust is never changed.
  The scanner runs only when the engine's image is the release's: its layers' diff IDs, its
  entrypoint, command, environment, working directory and user those of the config the release
  names (one tagged so by another image is loaded over), and it runs by the image ID checked, so a
  tag moved meanwhile runs nothing else
  (an install made offline, or `--offline`, takes the one loaded by tag under the install's own
  prefix, `<prefix>/<name>-audit:<tag>`, whatever `--registry` reads,
  never pulls, and `audit` refuses `--version` — `sbom export --version` pulls no image and
  takes it; the SBOMs are still read from the registry the install records). Before the scans, grype's database is brought up to date once (`grype
  db update`; `--db` imports the file instead), and no scan checks it again. It prints and exits as the publisher's `stowage audit` does
  (the verdict first, each block's advisory table, `--all`, `--json`, `--sarif`, `--fail-on`, `--db`, `not audited: <why>`, its hints in
  its own command line: `<short>-stow audit … --all`), each artifact's findings given what its
  newest VEX by a trusted key says of them (read from the same registry, beside its SBOM: no Go
  vulnerability database and no govulncheck on the install; see "VEX" in [publisher](publisher.md)),
  and the findings the release's gate accepted marked so, from the gate record its installer
  index carries by a trusted key (an installer's copy of its release, and an install's, name no
  installer digest: the audit takes it from the manifest under the release's own tag — whatever
  channel the install follows now, yanked or not — signed by a trusted key and the same build,
  every other artifact alike; one it cannot read, or another build, leaves the installer
  unaudited and no record read, logged and said in the verdict, `the release's audit gate is not
  applied: the installer, which carries its record, is not read (<why>); nothing is accepted` —
  under `--fail-on gate`, an error) (read from the same registry, a mirror's included: an export
  carries it with the installer): `accepted until <date>: <reason>`, still counted by `--fail-on
  <severity>` (the operator's own level), and `--fail-on gate` exits 1 where the release's gate,
  run now, would refuse —
  refused before any scan, exit 3, on a release that records none (see "The gate record" and
  `audit` in [publisher](publisher.md)). The scanner's database is kept in
  `<dir>/.stowage-grype` (about 1 GB; in the user's cache dir when the directory holds no
  install). A disk's SBOM is its bundle's: it is scanned once, and the summary counts a finding
  shared by several artifacts once. A release that is not signed, or was shipped before releases carried SBOMs (no
  scanner), is refused, and so is a directory holding another project's install.

- A `--dir` (given or asked) whose name holds a control character (a line break, a tab, a NUL…)
  is refused before anything is written (`--dir "…": a directory name cannot hold a control
  character …`): the host's systemd units name it.
- **What makes a directory an install**: its `.env` holding `STOWAGE_NAME`, which every install
  records. A `.env` without it — one that reads as `KEY='value'` lines, or one that does not read
  and has no line starting `STOWAGE_NAME=` (a checkout of the project's source with its own
  `.env` for development, where the default `--dir ./<name>` may point) — is no install: a verb
  that needs one is refused as for a directory with none (exit 3, `absent` in `--json`: `<dir>
  holds no install: <dir>/.env is not an install's record (it holds no STOWAGE_NAME; the installer
  did not write it)`, fix `give the --dir of the install`), `audit` and `sbom export` read this
  installer's release as anywhere else, `tune --apply` consents to no L4 allowlist or gateway
  there (`note: no install in <dir> (--dir): … are applied once one is`), `registry-login`
  records no login, and `install` never replaces that `.env`: it is refused,
  exit 3 (`<dir> holds no install, and an install there would replace its .env: …`, fix `give
  --dir a directory of the install's own (a new or empty one)`). A `.env` that does not read but
  has a `STOWAGE_NAME=` line is an install's damaged record: every verb is refused with the line
  that does not read (`<dir>/.env:<n>: not KEY='value'`), never taken for no install.
- Defaults: `--dir ./<name>`, `--address 127.0.0.1` (a 127.x address or `::1`, recorded bare
  in `STOWAGE_LOOPBACK_ADDRESS` — Compose's port syntax takes `::1:8080:80` — and bracketed in
  the routes' URLs, `http://[::1]:8080`; `localhost` is 127.0.0.1, and its URL `http://localhost:…`;
  any other address, a zone included, is refused), `--http-port` the project's `front.http_port`,
  else 80, `--https-port` its `front.https_port`, else 443. `--ports` and `--address` are for loopback
  mode only, and `--http-port` / `--https-port` for TLS mode only; the two ports must differ.
  `--cert` or `--key` alone picks `byo`.
- `--ipv6` turns IPv6 on for the stack's default network (`enable_ipv6` in the front's compose
  file; Docker ≥ 27.0 gives it a unique local /64 and forwards the published ports over IPv6 to
  the front itself), so the front sees each IPv6 client's own address — its source allowlists
  and `forward_auth` judge it. Off (the default), an IPv6 client still reaches a TLS front, through
  Docker's userland proxy, but the front sees the bridge's IPv4 gateway instead of it. Recorded as
  `STOWAGE_IPV6` (`true` or `false`, `false` when never given); a re-run without the flag keeps
  it, `--ipv6=false` turns it off. With `--ipv6` the default network carries the label
  `io.stowage.ipv6: "true"` (without it, the front's compose file says nothing of the network, so
  a project's own definition, an external one included, stands): a run whose choice differs from
  the label stops the stack first (`docker compose down --remove-orphans`, volumes kept; a Compose
  that does not make a changed network again would keep it), then starts it on a new one; IPv6
  the project's compose file or the daemon gives the network by itself never stops it. With `--ipv6` (not under
  `--dry-run`), the checks before anything is written make and remove a network of their own with IPv6
  (`stowage-ipv6-check-<random>`, labelled `io.stowage.probe=true`): an engine that cannot is
  refused, the install as it was. The VM takes it from
  `vm create --ipv6`.
- `--tune-profile default|network` chooses the stack's tuning profile over the release's
  `tune.profile` (see "Network tuning" ([tuning](tuning.md))), for a host whose load differs; `release` gives the choice
  back to the release. Recorded as `STOWAGE_TUNE_PROFILE` (absent: the release's); a re-run
  without the flag keeps it. A change of profile changes the containers' settings, so the next
  start recreates the services; it never changes the host's own settings (`tune --apply` does).
  The VM takes it from `vm create --tune-profile`.
- `--interface ROLE=NIC` (repeatable) names the NIC of this host playing a role of the release's
  NICs (`host.interfaces`, not a `tun`), or the bridge or NIC in the place of a `kind: bridge` role (the
  VM's alone: without the flag, nothing is forwarded for it): the parent of a service's address of its own
  (`services.<name>.interface`). Recorded as `STOWAGE_INTERFACE_<ROLE>` (the role upper-cased);
  `ROLE=` removes it, a re-run without the flag keeps it. A role the release does not name, or a
  NIC that is not an interface's name (letters, digits and `_ . : @ -`, at most 15), is refused;
  so is the flag on the VM, which names its NICs by their roles (`vm create --interface`).
- `--registry PREFIX` pulls the images from a mirror holding the same `<name>-<key>`
  repositories (and `<name>-release` and `<name>-installer`, which `upgrade --version` reads
  there). The project's pull account is never sent there: the pulls use the install's own login
  for the mirror's host (`--registry-login-file`), else the operator's own `docker login`.
- `--registry-ca FILE` is a PEM file of the certificate authority the registry's certificate
  chains to — a mirror's own CA (certificates only: a file holding a private key, or nothing
  else, is refused, before anything is written). The installer's own reads (`upgrade
  --version`) trust it besides the system's (`k8s`, `mirror` and `vm create` trust only the
  `--registry-ca` they are given, never a file in a directory; the recorded file is read only
  in a directory an install owns, one with its `.env`); the install keeps it as `<dir>/registry-ca.pem`
  (0644), and later runs trust that file. Before pulling, the installer gives it to the Docker
  daemon as `/etc/docker/certs.d/<host[:port]>/ca.crt` (an IPv6 host bracketed,
  `[fd00::5]:5000`; none for a loopback registry, `127.x` or `[::1]`), which only root writes: when the run may
  not, it stops before writing anything and prints the `install -D -m 0644 …` to run as root. A
  `ca.crt` already there holding the CA's certificates (alone or in a bundle) is kept; one that
  does not is refused, never replaced. A first install that fails keeps the `ca.crt` it wrote (it
  holds the CA given, which another install from that registry may rely on as soon as it is
  there; remove it as root if the registry is not used); a `registry-ca.pem` that was in the
  directory before is replaced by the CA given, not removed. A loopback registry gets
  none (the daemon takes it as insecure). The daemon is this machine's: a remote `DOCKER_HOST`
  or rootless Docker (`~/.config/docker/certs.d`) needs the file put there by hand.
  `--registry` and `--registry-ca` are recorded at the first install: a re-run given either is
  refused.
- `--registry-login-file FILE` (`-` for standard input, which no other flag of the run may name;
  an empty value is refused) gives the install its own registry login: a Docker config holding one
  `auths` entry, `{"auths": {"HOST": {"auth": "BASE64(USER:PASSWORD)"}}}` (or `username` and
  `password` for `auth`; a credential store's login is not in a file and is refused), at most a
  few KiB, for the host of the release's own registry or of the install's mirror (`--registry`, or
  the one recorded); another host, or a file that does not read, is refused before anything is
  written, its error never quoting the file. The operator mints one per install in the registry:
  revoking one install's login leaves every other install pulling. It is recorded beside the
  install directory as `<dir>.registry-login.json` (0600, its owner's alone; outside the directory,
  so `upgrade` and `rollback`, which move the install's state, keep it) before anything is pulled;
  a re-run with the flag replaces it, one without keeps it, `--dry-run` writes none, and a run
  (a first install or a re-run) that fails before the images are fetched with it puts the login
  held before back (0600; `the run failed: the login held before it is restored in …`), or removes
  the one it wrote where none was held; one that fails after keeps the new login, which pulled
  (`the run failed after the images were fetched with the login it recorded: the login stays`). The install's reads of that host take it: the
  pulls (through the same private Docker config as the pull account), `upgrade --version`,
  `updates` and the release reads. On the release's own registry the account a read takes is, in
  order: the password the pull account's variable (`token_env`) gives this run, then the login
  held, then the account baked into the installer — an install without a login keeps pulling with
  the baked one. On a mirror it is the login held for the mirror's host, never the pull account;
  a login is never sent to another host. `registry-login FILE|-` records one on an install that
  exists (replacing the one held; a directory holding no install is refused, its first install
  taking the flag), `--remove` removes it (the release's own registry then reads with the pull
  account again, a mirror without a login); it runs as the install's owner, as the other verbs.
  `status` prints `login     held for HOST` (`login     unreadable: …` naming the file and the fix
  when it does not read, the reads of that host then failing), `status --json` `registry_login`;
  never the login itself, which no log, output or `.env` holds. `secrets export` does not carry
  it: it is the operator's credential for this machine, given again to a machine made again.
  `uninstall --data` deletes it with the directory; `uninstall` keeps it.
- `--answers FILE` is a YAML map, `KEY: value`; a file input's also `KEY: {file: PATH}` (see "File inputs"), the path relative to the answers file.
  Its reserved `tls` section gives the front's TLS settings to an install or its re-run, on Docker and on the VM, as `--tls`, `--cert`, `--key`, `--ca` and `--client-ca` do, a flag winning over the file:
  `tls: { mode: byo, cert: front.crt, key: front.key, ca: root.pem, client_ca: root.pem }`, every field optional, a relative path relative to the answers file (no `~`, as `{file: PATH}`), and `none` for `ca` or `client_ca` the flags' word (`./none` is a file). A flag wins whole: `--cert` or `--key` replaces the section's `mode`, `cert`, `key` and `ca`; `--tls` with a mode other than `byo` replaces `mode` and leaves out `cert`, `key` and `ca`; `--domains` replaces a section's `mode: none` (loopback serves no domain); `--ca` and `--client-ca` replace only their own. The run logs which flags the section stands in for, as a later check names those flags (`the tls section of FILE gives --tls, --cert`), and which fields a flag left out; a file left out need not exist. The flags' checks apply unchanged, so a re-run given the section replaces the certificate as `--cert` and `--key` do; left out, a re-run keeps what the install recorded. A re-run that reads a new certificate refuses a domain `--domains` or `--set` gives that is no domain name before it reads the files, as a first install does (`--domains <route>: "<v>" is not a domain name …`, `KEY: …`).
  A field it does not know, one given twice or empty, a mode that is no TLS mode and a file it takes that does not exist are refused, naming the file and the field. `vm create` takes it too, its material given over SSH ("Given over SSH"). Refused too: the section on any other command taking `--answers` (`upgrade`, `k8s install`, `k8s upgrade`; on Kubernetes the chart's ingress serves the routes): remove it for that command.
- `--given FILE|-` takes what another install gives, in the clear, at most 1 MiB, strict YAML: `project`, `inputs` of KEY: value with a file input as `stowage-file:<base64>`, `tls` of `cert`, `key`, `ca`, `client_ca` as PEM (a certificate picks `byo`). An empty value is refused, as for `--kit` and `--kit-code-file`, so a script's unset variable cannot drop them. It is refused when encrypted, for another project, holding nothing, or with a `cert` or `key` alone or a `ca` without its `cert`. Its inputs are taken as an answers file's and its TLS material as `--cert`, `--key`, `--ca` and `--client-ca`: `--set`, an exported variable, `--answers` and the flags win, what they leave out of its `tls` logged (`--given: tls: cert, key left out, as the flags given decide`), and the form asks the rest. On a re-run its values replace the recorded ones, each change logged. An input the project declares for other shapes alone is left out and logged (`--given: KEY left out: not an input of the docker shape`), and it is refused when that leaves it nothing, so it cannot end a VM's wait for what `vm create` gives (`--given: nothing in the file is for this install: …`). One this install does not ask, undeclared or of another TLS mode (`when`), is refused as any (`no input of this install is named KEY`, naming the mode that asks it): on a first install `--tls` such a mode; on a re-run, which cannot cross between loopback and a TLS mode, get a new file from its issuer or make a new install. TLS material this install cannot take is refused as its flag is, and the message names that flag (`--ca: …`). The bootstrap script run from its file (`sh <name>.sh --kit - < FILE`) leaves standard input to the installer, whatever it is; arriving on standard input itself (`… | sh -s --`), it gives the installer the terminal, so `-` has nothing to read: save it first. With `-`, or any other run whose standard input is no terminal, nothing is asked: the form's questions take their defaults, and a kit's code must come from `--kit-code-file` or `STOWAGE_KIT_CODE`.
- `--kit FILE|-` takes the same material sealed with a code: a handoff kit. A kit is age, armored, to a scrypt recipient (work factor at most 18), at most 2 MiB, holding at most 1 MiB of strict YAML: `format: stowage-kit/v1`, `for` (the project), `expires` (RFC 3339), and optionally `name`, `instance`, `issued`, `inputs` and `tls` as in `--given`. So `age --passphrase --armor` makes one. It is refused with the wrong code or a changed file (`--kit: this code does not open it: …`), when not armored, in another format, for another project, at or past `expires` by this machine's clock (which is no revocation), and as `--given` is for what it holds; left-out material is logged under `--kit`, and `--kit: "NAME", instance "I", until T` names what was opened. It never logs the code, and logs a value as any re-run does: a secret `<redacted>`, a non-secret in the clear (`changing KEY: old → new`). The code comes from `--kit-code-file FILE` (at most 4096 bytes, surrounding space ignored), else the variable `STOWAGE_KIT_CODE` (removed from the environment once read, so no program the run starts inherits it), else it is asked, unechoed, on the terminal (a plain line under `--accessible`); with none of them, or `--no-input` without the first two, the run is refused naming them. A file that is no kit is refused before the code is asked. A wrong code is not asked again: run it again. `--given` with `--kit` or `--kit-code-file`, `--kit-code-file` without `--kit`, and either with `--secrets` are refused. `upgrade`, on Docker and on the VM, refuses all three (`--kit: an upgrade takes none of it: …`), naming the re-run that takes them.
- `--dry-run` on a first install prints every `KEY=VALUE` `.env` would record (secrets
  `<redacted>`) and writes nothing. On a re-run, it logs the changes a run would record and says
  the stack would be brought up again.
- `status` prints the release (version, revision), the registry, the stack's tuning profile and
  whose it is (`tune      network (operator)`, or `(release)`: the profile of the release the
  install runs, read from the installer it keeps when another release's runs `status`; `(release:
  unknown, run the installed release's installer)` when neither carries it), then, while the first install
  has not finished, `not finished: the first install failed (<the first line of its error>); a
  re-run of the installer with --dir D finishes it` (or `… runs, or was stopped; …`); while a
  restore left the volumes half restored, `not running: a restore left <name>'s volumes half
  restored … (or a restore is running)` instead; each
  route's URL (after it, while an install given `--secrets` awaits its data, `awaiting its data:
  made again by --secrets: `<short>-stow backup config --dir D` with the old install's
  destination, then `<short>-stow restore OBJECT --dir D` loads a backup of it (with
  --unrecorded, unchecked, when the secrets file held no STOWAGE_BACKUP_KEY)`; on a release that runs no backups, `… made
  again by --secrets: load a backup of it by hand, then `<short>-stow provision --dir D``; in the
  `acme` or `dns-cloudflare` mode, then `the front waits for the restore, which brings its
  certificates back (…): its routes are not served until then`), each `l4` route as `<name> <protocol>/<port>` followed by its endpoint when it has
  an `address_input` (`echo      tcp/17007 localhost:17007`) and where it listens (`· on
  192.0.2.7 alone` from its `bind_input`, else `· on every address, open to whoever reaches this
  host`, adding `(<BIND_INPUT> gives it one address)` when the route has a `bind_input`; `· not
  served: <service>'s profiles are off` when the service it reaches runs in no profile on), `endpoint  <URL>` when the spec names an `endpoint` (that route's URL), a `tunable   KEY=value` line per advanced input (`(not set)` when none is
  recorded — the compose file's default, or off for one the front reads — a secret one
  `<redacted>`), in byo mode `cert      <its names>, valid until <date> (<N> days)` and, from 30
  days before that date or once it passed, `warning: the certificate expires in N day(s), …` (or
  `expired on …`) naming the re-run that renews it, a `warning: the TLS chain holds "<CA>", a CA with a P-256 key: Windows distrusts such roots from 2027-02-23, and Chrome, Edge and WebView2 refuse such a chain from 2027-03-15; <fix>` line for each source of one (see **P-256 CAs** below) and `warning: the client CA holds "<CA>", …` for the client CA, with `hooks.maintenance.disk_pressure` a
  `pressure  <level>: <used>% used (soft …, hard …)` line and the watch's last POST, `docker
  compose ps --all`, and a line for each service down (`warning: which services are down could
  not be read: …` when compose ps or its JSON fails): `down: <service> <why>`, where a service is
  down when its container exited with a code other than 0, restarts, is dead, is being removed
  or was created and never started, or a service the stack declares (`compose config
  --services`) has no container at all (`missing: no container`; a `compose run` container left
  exited is no service's and never down) (`exited 137 (SIGKILL), OOM-killed (memory limit 96 MiB)`: its exit code, whether its memory
  cgroup killed it, the memory limit its container runs with, and the signal an exit of 128+N
  tells, N from 1 to 64: `(SIGTERM)` for 143, `(SIGKILL)` for 137, `SIGHUP` to `SIGTERM` by name,
  `(signal N)` for the others). A container exited 0 is not down (a one-shot that finished, which
  Compose does not tell from a long-running service that stopped of itself). One the operator
  stopped (`stop SERVICE`) is down when its process exits non-zero, its signal saying so (`exited
  143 (SIGTERM)`, `130 (SIGINT)` for a `stop_signal: SIGINT`, `137 (SIGKILL)` after the stop's
  timeout), and not down when it exits 0 on its stop signal: Docker records no stop's author. A crashed replica of a scaled service is down, and so is a
  start-first overlap's failed new container that could not be removed (the start warned of it).
- `status --json`, `describe` (`--json`), `--json` on the verbs that change an install and the
  exit status of every run: the machine interface, in [machine-interface.md](machine-interface.md).
- `ps` prints `docker compose ps --all` of the stack (the front among its services), `--json`
  Compose's JSON, one service per line; on a terminal, the table every shape's `ps` prints
  (service, state and health, image, with a header, then a `down:` line per service down), read
  from that JSON ([machine-interface.md](machine-interface.md#plain-and-styled-text)). `logs SERVICE` prints a service's last `--tail` lines
  (1 to 5000, default 200, no colour), and with `--follow` the lines it writes next until
  interrupted. `restart`, `stop` and `start SERVICE` run Compose's verb on one service, under
  the install's lifecycle lock (refused while a provision, upgrade, rollback or reset-db runs,
  and while a restore left the volumes half restored); a service `stop` stops stays stopped until
  `start`, or until a run brings the stack up again (a re-run, `upgrade`, `rollback`,
  `reset-db`). A name that is no service of the stack is refused, naming them.
- `exec [--stdin] SERVICE -- COMMAND [ARG…]` runs the command in the service's running container
  (`docker compose exec`), with a terminal when standard input is one; without one (`-T`), the
  command reads this command's standard input only with `--stdin` (`-i`), else none, as on the VM,
  so one command line drives either shape; a pipe or a non-empty file it drops is warned
  (`warning: this command's standard input is a pipe or a file, which exec passes only with
  --stdin (-i): the command reads none`). The run exits with the command's exit status. The
  command goes after `--`.
- `schema` reads the database's schema as `rollback` checks it, on the running stack (the
  project's `database.schema_compat`; refused without one), beside whatever else runs: it takes no
  lock, and a `command` provider's containers are its own (`…-stowage-schema-<id>`), which a run that
  takes the stack down, or makes its networks again, removes (see "The stack taken down" below): `migration  N`; when the install
  keeps a release for `rollback`, `kept       V (revision R), at migration M before the upgrade:
  \`rollback\` goes back to it` and `barriers   after M: <the barriers, or none>`. `--after N`
  reports the barriers after migration N instead. `--json` prints `{"migration", "kept":
  {"project_version", "revision", "schema"}, "after", "barriers"}`, the absent ones left out.
- The stack taken down: `uninstall`, `reset-db`, and a start that makes the stack's networks again
  (`--ipv6` changed, the host's MTU too) run `docker compose down`, which leaves a network a
  container still uses and exits 0. So each first removes, by force, the containers that read the
  stack without the lifecycle lock: the `schema` verb's, a `command` health check's, the one `secrets
  export` reads the front's CA in, each labelled `io.stowage.reader=<the Unix time its run is over
  by>`. The run they belong to fails with `its container was killed (exit 137): by a run that takes
  the stack down (…), else for want of memory: …`: run it again. `secrets export` then writes
  nothing (`nothing exported: …`), as when its read of the CA fails otherwise beside a lifecycle
  run. A health check killed so judged nothing: the VM's health gate asks once more where that was
  its last poll, and its daemon does not reuse that answer. A network another container keeps (one
  attached by hand, a `docker compose run` of yours) then fails the run that needs it gone, before a
  volume is deleted or the stack started, naming both: `the stack is stopped, but not its networks
  removed: <network> is held by <containers>: disconnect each container (`docker network disconnect
  --force NETWORK CONTAINER`) or remove it, then run again`. `uninstall` needs every network the
  stack makes gone, a start the ones it makes again; `reset-db` none. Any other network held (one
  whose MTU the compose file sets, one an earlier release left) is a warning, and the run goes on
  (`warning: <network> is held by <containers>: the network stays as it is`).
  Any start (an install, an upgrade, a rollback, a re-run) whose networks differ from the
  last one's that came up, or that finds none recorded (`.stowage-networks`), removes those
  containers too, as Compose makes a changed network again and fails on one in use, the stack
  stopped; a start whose networks did not change removes none. One that comes on a network meanwhile
  is removed and Compose run once more (`a network of the stack was in use as it was made again:
  …`). A container a killed run left goes at the next `schema` or lifecycle run past its label's
  time.
- `uninstall` removes the install's containers and networks (`docker compose down
  --remove-orphans`, the containers a hook or a schema check left among them). The data — the
  stack's volumes and the install directory (its `.env` and secrets, the dumps, the release kept
  for `rollback`) — is kept, and it prints `kept: its volumes and D (its secrets): \`D/<short>-stow
  --dir D\` installs it again on them, \`… uninstall --data --dir D\` deletes them`; with `--data`
  (or "Yes, and delete the data" on a terminal) it deletes the stack's volumes, each by its name
  (`deleting the volume V`), and the anonymous ones its containers mounted, once its containers and
  networks are gone, and then the directory, with the backups kept on the host in it, said in
  the question, the log and `--dry-run` (`…, with the backups kept on the host (N)`). Compose sees the services of the profiles turned on
  alone: the volumes and networks it made for a profile an input turned off since, or for an
  earlier release, carry the install's `com.docker.compose.project` label, and go too — the volumes
  with `--data` alone, each named (`deleting the volume V, the stack's, which no service it runs
  now names`; one in use fails as the others do, `the volume V (…): …`), the networks either way,
  one that cannot be removed being a warning (`the network N stays (\`docker network rm N\` removes
  it): …`). Never deleted: a volume or network the compose files declare `external`, whether or not a
  service names it, though it carries the install's label (an earlier release made it); and a volume
  labelled with another Compose project, though the compose file names it as the stack's. When a compose
  file leaves unknown which are external (a `name:` whose variable has no value, an `include:`),
  nothing goes on its label alone but the volumes the installer made itself
  (`<project>_stowage-update-<service>`), and the last lines say what is left: `<name> in D is
  uninstalled, its data deleted but for N volumes that may not be its own`, then for each `kept: V:
  \`docker volume rm V\` deletes it`. Each volume that stays is said, with why (`note: the volume V stays
  (\`docker volume rm V\` deletes it): …`). `--dry-run --data` lists every volume it would delete, the
  anonymous ones too (`…, and the anonymous V`), and those that stay. One that fails says what is left, and `uninstall
  --data` again finishes: a volume a container still uses keeps the directory and its secrets
  (`the volume V (\`docker ps --all --filter volume=V\` lists the containers using it): …`). It asks on a terminal ("No", "Yes, and keep the
  data", "Yes, and delete the data"; default no); without one, or with `--no-input`, it refuses
  unless `--yes`, which keeps the data unless `--data`. The install's timers on the host — the
  scheduled backup's and the disk-pressure watch's units — are disabled and removed either way;
  a later install on the kept data writes both again (the schedule from the settings `backup
  config` keeps in D). The network declarations `tune --apply` applied (see "A Docker host's
  gateway") are removed too, as `tune --revert` removes them, consent included: a later install
  applies them again only after another `tune --apply`; without root it refuses first (`the
  stack's network declarations are applied on this host (tune --apply), and removing them takes
  root: …`). A record that does not read refuses the uninstall before anything goes (`…: fix or
  remove it, then uninstall again`); one of another directory (copied there) is left as it is
  (`note: …: left as it is`); one of a directory gone (moved) is this install's, removed. Removing a unit written as root takes root: a run as another user refuses
  before anything goes (`<unit> is the install's, and removing it takes root: run \`sudo … uninstall
  --dir D\``). It runs under the install's lifecycle
  lock, and refuses a directory holding an install of another project. `--dry-run` prints what
  it would remove and keep. The host's own settings (`tune`) are not touched.
- The lock files Stowage makes in the install directory (`.stowage.lock`, `.stowage-host.lock`,
  `.stowage-settings.lock`, `.stowage-inputs.lock`) are 0600 and the directory owner's: one a run
  through `sudo` makes, or finds root's, it gives to that owner, so their own next run opens it. A
  symbolic link in a lock's place is refused.
- A failed first install removes the directory it created. Each run takes the install's lifecycle
  lock (`.stowage.lock`, made again when absent) on the file at its path: one removed or replaced
  while the run waited is opened again. A run whose install is gone once it holds the lock (its
  directory or `.env` removed meanwhile: an uninstall, another first install into the same `--dir`
  that failed) is refused: `the install in <dir> was removed before this run held its lock
  (an uninstall, or a first install that failed)`, fix `run again`; so is one finding another
  project's install there once it holds the lock (an uninstall, then an install, meanwhile): `the
  install in <dir> was replaced by another before this run held for its lock` (the same project
  installed again there is the install the run goes on with). A run that takes the lock
  without waiting (`uninstall`, `tune --apply` and `--revert` of a gateway, a service's
  `restart`/`stop`/`start` through the VM's daemon, the VM's restore and its rollback's reboot) on a
  directory that does not exist is refused as no install: `no install in <dir>: the directory does
  not exist (none made there, or an uninstall removed it)`, fix `give the --dir of an install, or
  install again` (`install again` on the VM).
- The install directory holds:
  - `.env`, the project's `compose.yaml`, `.env.prev` and `.stowage-changing` (a re-run's
    changes, above);
  - `.stowage-installing`, from the first install's `.env` until its stack came up and the
    provision hook ran (or `--no-provision` skipped it): empty while a run is under way or after
    a reboot or a stop cut one, `failed: <the first line of its error, at most 300 bytes>` once
    one failed (a second line `stack: up` when the stack had come up and the hook failed); a
    re-run, `reset-db` or an upgrade whose stack comes up removes it, and so does `provision`
    after a `stack: up` failure (it brings nothing up itself); a dry run or a refused re-run
    leaves it as it is;
  - the files Stowage adds: `stowage-front.yaml` and `stowage-front.Caddyfile` (the front; without
    one, the first carries the L4 ports and the host API alone and the second is a comment),
    `stowage-front-client-ca/ca.pem` (the client CA `--client-ca` gave),
    `stowage-front-acme-ca/root.pem` (the ACME CA's root `--acme-ca-root` gave),
    `stowage-content.yaml`, `stowage-provision.yaml`, `stowage-schema.yaml`
    (and `.stowage-schema-<id>.yaml` while the `schema` verb's command runs: one a killed verb left
    goes at a `schema` or lifecycle run two hours later, as a health check's does).
    `stowage-content.yaml` labels each service that mounts a compose `configs:` entry with inline
    `content:` or a `secrets:` entry from an `environment:` variable with an HMAC-SHA256 of what
    Compose renders into it (`io.stowage.content: hmac-sha256:…`), rewritten from `docker compose
    config` before each start, and reset (no label) whenever the stack's files are written with
    another compose file, as its labels name that compose file's services: Compose copies these into a
    container as it makes it, and makes none again when only they change, so the label makes their change the service's own, and the
    start recreates it. A file-backed config is a bind mount, which a change reaches as it is. The
    HMAC's key is the install's own, `.stowage-content.key` (0600, made at the first start), so a
    label tells nothing of the secrets it covers; a lost key only recreates those services once.
    On the VM the same file runs each `l4` route's service on the host's network and maps the
    names between it and the rest of the stack (see "L4 routes on the VM"). It gives the front
    (`stowage-front`) the `logging:` every other service of the stack sets alike, driver and
    options, as Compose renders them (variables, `extends` and profiles resolved), so the front's
    lines go where theirs do (`journald`, `none` or any other); when they differ, or one sets
    none, the front logs with the daemon's default (`lint` warns of it). Compose recreates the
    front when it changes, at the next start. On Kubernetes no front is added: the chart's pods log
    through the node's container runtime.
    The same file gives each service with a network namespace of its own (no `network_mode`, or
    `network_mode: bridge`, and not an L4 route's on the VM) the network settings a namespace keeps apart from the host's, by the
    stack's tuning profile: the host's own values, and on the `network` profile its values where
    the host holds less; each service its open files (`ulimits.nofile`); and each bridge network
    the stack makes the host route's MTU — each as "Network tuning" (under the installer) says,
    and none on Docker Desktop; a start whose `docker info` does not answer fails rather than
    drop them. The network profile's values follow RAM by doubling (the buffer is a power of
    two), so a small change of RAM recreates nothing. A change of them (the host's values, its
    RAM or the profile changed) recreates the services at the next start, as any change of the
    service does; a change of the host's MTU makes the networks again.
    The same file gives each service of `services` its memory limit, its cores and its address of
    its own — see "What a service asks of the host" ([host](host.md)).
    An install made by an earlier Stowage has no `stowage-content.yaml` until its next start, and
    a rollback to a release it kept removes the file (the labels go with their compose file);
  - `provision.env` and the hook's `outputs` file;
  - `.stowage-restore-awaited`, written by an install given `--secrets` that awaits its data
    (with the provision values it gives, before its stack starts): while it is there no run provisions; `provision`, a
    `restore` that loaded and `reset-db` remove it;
  - `<short>-stow`, `tls/cert.pem` and `tls/key.pem` (`byo`);
  - `snapshots/`, `.stowage-prev/`, `.stowage-failed/`, `.stowage-next-*/` (an installer
    `upgrade --version` fetched, kept only when its run failed), `.stowage-crossed` (the releases
    a `reset-db --new-baseline` crossed from and to, until the next upgrade), `.stowage.lock` (the run
    lock), `.stowage-dumps.json` (the record of the dumps in `snapshots/`: each one's SHA-256 and
    the release and schema baseline it was taken from), `.stowage-uninstall-volumes` (the anonymous
    volumes an `uninstall --data` that failed has yet to delete), `.stowage-inputs.lock` (held while a
    `command` provider's container mounts input files: none is removed under it; a start that has
    some to remove waits up to 5 s for it, then warns, `removing the files of the inputs' earlier
    values: a command of the project still mounts them …`, and the next start removes them) and, on the VM,
    `.stowage-crossing-boot` (the id of the boot that crosses a schema baseline).

  The front keeps its certificates in the volume `stowage-front-data`, its user's (see the front below).

- Inputs: `--set`, then the environment, then `--answers`, then — on a terminal — one form asks for
  the rest, then the spec default (which
  may name an earlier input, `${KEY}`, including one just answered). Any field can be revisited
  (Shift+Tab), and a review screen then offers to install, change an answer or quit writing
  nothing. A secret input is never echoed. With no terminal, or `--no-input`, nothing is asked; every missing required input is
  then reported at once. `--accessible` (or `ACCESSIBLE` set, or `TERM=dumb`) asks with plain line
  prompts for screen readers; there, Enter takes the default, a question already answered (an
  earlier pass after "Change an answer", or an answer given) shows its answer (a secret as `(set,
  hidden)`) and offers `1. Keep it` (Enter) or `2. Answer again`, where Enter goes back to the
  default (or leaves it empty), and end of input aborts like Ctrl-C. Before that form, the install directory is asked on its
  own (unless `--dir` was given; `~/` is expanded; its default is the one a run without `--dir` acts on, below), the host is checked (Docker, Compose, the
  directory), then how the front serves is chosen (unless given) and its ports checked, so a
  refusal never discards answers; ports are checked again after the form, whose review can also
  go back to how the front serves, keeping the answers. A key that names no input is an error.
- Nothing is pulled or written before every check passed: every value decided and recordable,
  Docker and Compose ≥ 2.20 (and Docker ≥ 27.0 with `--ipv6`), free ports (on 127.0.0.1, the
  default, `::1` too: `localhost` names both, an IPv6 host trying `::1` first), a loopback address, no foreign `compose.yaml` in the
  directory. Images are pulled by digest, only those not already present, and only those the
  install runs: the image of each compose service of no profile or of a profile an input turns on
  (the one its input chooses, for a service whose image an input chooses: `services.<name>.image`
  in [spec](spec.md)), the images the hooks and handoffs run, and the one whose label the `sql`
  schema check reads (`reads_newer_image`). A re-run pulls what its new values run before it
  records them. Every key's
  `STOWAGE_IMAGE_<KEY>` is recorded all the same, so a re-run turning a profile on or choosing
  another image pulls it then. When the project has a
  `token` pull account (the one baked into the installer, or its password from the named
  variable, which wins in a rotation), the pulls read it from a private Docker config that the
  installer writes and then removes. It never runs `docker login`: the operator's own config and
  credential store are untouched, and the operator's current Docker context is kept. `docker
  compose up` and the provision hook's run take the same config, so an image removed meanwhile
  (a prune) is pulled again with the account rather than anonymously; and when `up` fails while
  one of the release's images is gone from the engine (Compose then cannot create its container),
  the installer pulls the missing ones again and starts the stack once more. With
  `docker-config` or `none`, a mirror, or no password, the pulls use the operator's own Docker
  login, and the installer says so. The front's image is the release's own, pulled from the
  project registry (or the mirror) by digest like the others. `--offline` uses the images the operator loaded, by
  the release's tag (`docker load` keeps tags, not digests): each must have an ID the release
  records (image, linux/amd64 manifest or config digest), or the same layers, entrypoint, command,
  environment, user, working directory, stop signal and health check as the config the release
  names (`<image> is <ID>, not the release's image` otherwise), and a tag is never pulled — on any later
  run either. Each missing one is named. Make the archive on any Docker host, whichever its image
  store (containerd or classic; an installer built by a Stowage before 0.78.0 needs the target's), e.g. `docker pull` each image by digest, then `docker save`. Load the front,
  `<prefix>/<name>-front:<tag>`, too.
- `.env` (0600) records every decision — every safe default included —
  as single-quoted values compose reads literally (a value with a `'`, a line break or a trailing
  `\`, or over 64 KiB, is refused, and so is a `.env` whose values total over 1 MiB, each counted
  as `KEY=value`: every compose and hook process gets them all in its environment — `the recorded
  values total N bytes, over 1048576: … give the largest inputs (K1, K2) shorter values`);
  its values win over the shell's environment on every run. Besides the values the compose file
  reads, it records the installer's own: `STOWAGE_REGISTRY` (the prefix images are pulled from),
  `STOWAGE_FRONT_IMAGE` (with a front), `STOWAGE_CHOWN_IMAGE` (a release with the volume helper), `STOWAGE_PORT_<ROUTE>` (loopback mode), `STOWAGE_HTTP_PORT` and
  `STOWAGE_HTTPS_PORT` (TLS mode), `STOWAGE_DERIVED` (the inputs holding their default that names another
  input, never given: a re-run expands it again) and `COMPOSE_PROJECT_NAME`. Edit none of them by hand. A `.env` whose `COMPOSE_PROJECT_NAME` is missing, empty,
  or set twice to different names is refused (exit 3) by every verb that reads the install, `uninstall --data` among them:
  the project is how the install's containers, networks and volumes are told from every other's on
  the host. The refusal prints the line to put back; the shell's variable never stands in for it. The compose project is
  `<name>-<directory name>-<hash of its path>`, so two installs in two directories stay two
  projects. The install keeps the installer that wrote it as `<dir>/<short>-stow` (the running file
  itself, checked to carry the release).
- A re-run (the installer again on a directory holding an install of the same release; a
  different release is an upgrade) finishes setup: it brings the stack up again and runs the
  provision hook again. Given nothing, it changes nothing recorded, and asks nothing. It changes
  what it is given, and only that:
  - `--set`, `--answers` and `--domains` (TLS modes) replace a recorded input, checked as a first
    install checks it (a required one cannot be emptied; a domain must be one, distinct from the
    other routes', and with `byo` covered by the install's certificate, which must not have
    expired). A loopback install takes no route's domain. The environment never changes a
    recorded value: an exported variable named like an input is ignored on a re-run. A key that
    names no input of the install is an error. An input whose default names another (`${KEY}`)
    and that was never given (`--set`, the environment, `--answers` or an answer on the form) follows
    that other: a re-run that changes it expands the default again (logged as any change, `changing
    KEY: old → new`; a value the input refuses is refused as a given one, naming the default). Given
    once, the input keeps its value from then on.
  - `--ports route=port` (loopback mode) or `--http-port` and `--https-port` (TLS modes) move the
    front; the other mode's flags are refused. Only a port the install does not already hold is
    checked free, so two routes may swap theirs. A port of the front `.env` records that is no
    port (not a number 1..65535 written plainly, without a sign or a leading zero: an edited
    `.env`), or one the mode serves that `.env` does not record, is refused (`<dir>/.env: the
    front's recorded port: STOWAGE_PORT_APP "70000" is not a TCP port`, or `… is not recorded`),
    its fix the flag that gives it (`--ports app=PORT`, `--http-port PORT`, `--https-port PORT`),
    unless the run gives that port; a TLS port the mode does not serve and `.env` does not record
    stands at the spec's. An `upgrade` refuses it the same way, its fix a re-run of the installer
    the install runs with that flag, then the upgrade (on the VM `sudo <short>-stow install
    --http-port PORT`, then the upgrade).
  - `--tls` moves the install to another TLS mode (between `acme`, `dns-cloudflare`, `byo` and
    `internal`; to or from loopback is a new install, refused), the inputs the new mode requires
    given with it (`--set STOWAGE_CLOUDFLARE_API_TOKEN=…` for `dns-cloudflare`) and the front's
    inputs it does not read removed from `.env` (logged `removing KEY`). `--cert` and `--key`
    (both; they alone pick `byo`) give a new `byo` certificate, checked as at a first install —
    a pair, unexpired, covering every route's domain — and given without `--ca`, it must chain
    to the install's CA (`tls/ca.pem`, kept) when there is one; `--ca` alone gives a new CA for
    the install's certificate, and `--ca none` publishes none. The new files are written into a
    new directory that takes `tls/`'s place, the replaced one kept as `tls.prev/` until the stack next
    comes up (a re-run, `secrets rotate`, `secrets set`, `reset-db`, an upgrade) (one already there, from a run that failed, is the last that came up: it is
    kept, and the failed files go). A move away
    from `byo` removes `tls/` once a re-run's stack came up in the new mode (also when the run
    that recorded the move failed). A re-run without `--tls` keeps the
    recorded mode even when the release no longer offers it. A new Cloudflare token is `--set STOWAGE_CLOUDFLARE_API_TOKEN=…`. The front is
    recreated whenever its configuration changes (the Caddyfile or the `byo` files, whose digest
    it carries as the label `io.stowage.front-config`).
  - An advanced input given empty is removed from `.env`: the compose file's default applies
    again.
  - What derives from them is computed again: each route's `STOWAGE_URL_<ROUTE>`, the
    `STOWAGE_PORT_<ROUTE>` or `STOWAGE_HTTP_PORT`/`STOWAGE_HTTPS_PORT`, each `l4` route's
    `STOWAGE_L4_<ROUTE>` and `COMPOSE_PROFILES`. The generated secrets are kept.
  - A value given as recorded is no change. Each change is logged as `changing KEY: old → new`
    (a secret input's values `<redacted>`) once the host checks passed. `.env.prev` (0600,
    secrets included) keeps the `.env` a change replaced: a change writes it from the `.env` it
    replaces, unless an earlier change has not come up since (marked by `.stowage-changing`,
    removed once a re-run's stack comes up and, unless `--no-provision`, its hook ran), so a
    second try never loses the values from before the first. An upgrade or a rollback removes
    both: values of another release are no way back; an upgrade then marks its own start
    (`.stowage-changing`, removed once its stack comes up), so a re-run after an upgrade whose
    start failed keeps no `.env.prev` of values that never came up, and says so (`no values of
    this release have come up yet (the upgrade to it did not)`, a failure naming `rollback`). `.env` is rewritten, then the stack is brought up
    again with it and the hook run. When a step after that fails, the changes stay recorded and
    the error says so, naming `.env.prev`: a re-run giving its values goes back. The `byo`
    certificate is read only for a domain that changes, so an expired one never stops a re-run
    (nor the VM's boot).
  - `--address`, `--registry`, `--registry-ca` and `--channel` are first-install only: a re-run
    given one is refused.
- `upgrade`, run by the new release's installer, moves an install of an earlier release (ordered
  by the scheme the release records; a `command` scheme is not checked) to it. It refuses, before
  anything changes, a release that drops the install's TLS mode, or names an input the release
  does not add (`--set` and `--answers` only give what it adds; on a terminal those are asked),
  or an install whose kept `<short>-stow` is not the installer of the release it runs (a rollback
  goes back with it). A route the release adds is decided as a first install decides it, and
  recorded as one records it (`STOWAGE_URL_<ROUTE>`; in loopback mode `STOWAGE_PORT_<ROUTE>` too;
  `--dry-run` prints them), the front then serving it:
  - in a TLS mode, on its `domain_input`: one the install records (a `path` route on a domain it
    serves) asks nothing; one the release adds is given as any added input (`--set`, `--answers`,
    asked on a terminal, else `missing required input(s)`), and one nothing asks is refused
    (`<name> <version> adds the route <r>, whose domain <KEY> nothing gives: --set
    <KEY>=<domain>`); routes the domains given make clash are refused (`<name> <version>: <a> and
    <b> both serve the domain <d>`); in `byo` mode the install's certificate must cover the domain of
    a route the release adds (`<name> <version> adds the route <r>: the install's certificate does
    not cover <domain> (<KEY>)`; one that does not read, or expired, is refused: `the install's
    certificate: …`), and is not read when the release adds none;
  - in loopback mode, on its port: `--ports route=port` (repeatable; a route the release adds
    alone: `--ports: the route <r> is recorded at the install, and an upgrade keeps its port`),
    else the release's `front.loopback_ports`, else refused (`<name> <version> adds the route <r>,
    which has no loopback port: give it one with --ports <r>=PORT`); a port another route has, an
    L4 route's, or one in use on the host is refused as at a first install (but the port the
    install records for a route the release removes, which its front holds: the added route takes
    it); on the VM, whose upgrade takes no flag, these refusals name none; `--ports` in a TLS mode
    is refused (`--ports is for loopback mode: …`).

  A route the install publishes whose `domain_input` it does not record (a release that renames
  the input) is refused, as is one it records empty. It also refuses:
  - an install of a later release (the message points to `rollback`);
  - `--set` of a value already recorded, which an upgrade keeps;
  - an install that a stopped rollback left, until `rollback` is run again;
  - `--offline` on an install that pulls.

  An install already on the release — the installer run is the one the install keeps — is
  upgraded to that version's latest revision on its channel, as `upgrade --version <its
  version>` does (the other flags passed on), so a fix shipped as a revision reaches it; with no
  later revision it is left as it is, with a note (`<dir> already runs <name> <version>
  (revision N)`), and so it is when the channel holds none of that version to move to (yanked,
  retired; logged: `no later revision of <name> <version> looked for: …`) or holds only an
  earlier revision (its own yanked); a channel that cannot be read (the registry unreachable)
  fails the upgrade, the install left as it is (`the channel could not be read: …; the install
  stays on <name> <version> (revision N)`, exit non-zero). An
  install made with `--offline`, which never pulls, is left as it is, with a note. The upgrade follows how the
  install pulls its images (an install made with `--offline` upgrades from loaded images). Then it pulls the images, dumps the database (`pg_dump` as the migrate role, gzip,
  `snapshots/<UTC time>.sql.gz`, 0600; a failed dump stops the upgrade; see "The dumps an upgrade takes" below), records the schema
  version, keeps the running release — compose files, `.env`, `provision.env`, installer — in
  `.stowage-prev/` (one level), writes `.env` (every recorded value kept but an input the release
  no longer declares, on any shape — dropped, with `input KEY is not in <name> <version>: dropped`,
  never asked again —; the release's added inputs, secrets and safe defaults decided as at a
  first install, and so is a recorded value the release's own check refuses (an element a set
  refuses, a narrower check, a table it picks no file of), noted first (`note: KEY: <name>
  <version> refuses the recorded value (<why>): it is given, asked or defaulted again`; a secret
  without the why) and warned when the value changes (`warning: KEY: …, so it is now "<new>"`, a
  secret `<redacted>`), so no recorded value the release refuses reaches its start; version, revision and images rewritten), starts it and provisions (a key the
  previous release's hook declared in `returns` and this one's does not is dropped from
  `provision.env`, with `the provision hook of <name> <version> no longer returns KEY: dropped`).
  `rollback` takes both back: the previous release's values `.env` lacks, and what its hook
  returned. A failure names the rollback. `--dry-run` prints the
  values that would change (secrets redacted).
- `updates` says which release an upgrade would move the install to: the latest revision of the
  version the channel's pointer names (the channel of the install's release, or `--channel C`),
  which `upgrade --version <that version>` installs, or with `--version V` V's latest revision
  on that channel, read from the registry the install pulls from (`STOWAGE_REGISTRY`, a mirror
  with the CA its first install recorded, read with the Docker client's login for the mirror's
  host where it asks for one; the project's registry with the pull account) and refused unless it
  is signed by a key the install trusts, as `upgrade --version` reads it (below). It prints
  `<release> on <channel>: <dir> runs <release>` and the release's changelog when it comes after
  the release the install runs (by the scheme the release records; revisions order one version;
  a `command` scheme calls any other version later: its order is the project's command, which
  runs where the project publishes, never in an installer, and the channel only moves forward by
  it; `upgrade --version` to it then needs `--unordered`) and has an
  installer; else `no upgrade on <channel>: <dir> runs <release>, the release found is
  <release>`, or for a later release published without an installer `no upgrade on <channel>:
  <dir> runs <release>; <release>, after it, was published without an installer, which
  \`upgrade --version\` fetches`. A later release on another channel than the install's (`--channel`) is shown,
  never offered, as `upgrade --version` reads the install's channel alone: `<dir> follows
  <channel>: \`upgrade --version\` moves it on <channel> alone` follows it. A channel with no pointer, a
  yanked pointer (`choose another release with --version: the channel's is yanked`), a pointer
  its tag no longer holds and a name that is no channel's (`"<name>" is not a channel name`) are
  refused or fail as the VM's `updates` does ([vm](vm.md)); an install made with `--offline` is
  refused (`updates: this install was made with --offline and never pulls: the new release's
  installer, its images loaded, upgrades it (\`upgrade --dir <dir>\`)`), as `upgrade --version`
  refuses it. An install another installer answers is refused, its fix naming the exact commands
  to run: kept by an installer of another short name (`<dir> holds an install of <name> kept by
  <other>-stow, not <short>-stow`), or by one whose keys this installer cannot tell (`… the keys
  the install trusts cannot be told …`), the fix is `run \`<kept> updates --dir <dir> [--channel
  C] [--version V]\` (<why>); an installer from before \`updates\` has none: \`<kept> upgrade
  --version <V, else <version>> --dry-run --dir <dir>\` checks that version`. A kept installer
  that does not read, or carries another release, fails or is refused with `<dir>/<short>-stow is
  not the installer of <name> <version> (revision <r>), which the install runs: \`updates\` reads
  the keys the install trusts from it (…)`, the refusal's fix running that release's installer
  with `--dir`, then `updates` again. `--json` prints the answer as one object ([machine interface](machine-interface.md#updates---json)).
  It changes nothing and runs with whichever installer of the project is at hand, as `upgrade
  --version`.
- `upgrade --version V`, run by any installer of the project (the one the install keeps,
  `<dir>/<short>-stow`, is the usual one), fetches V's installer and runs its `upgrade` with the other
  flags given (`--set`, `--answers`, `--ports`, `--no-input`, `--accessible`, `--dry-run`,
  `--no-provision`); its exit status is the command's. V is looked up among the release
  manifests (`<prefix>/<name>-release`) of the registry the install pulls from
  (`STOWAGE_REGISTRY`, a mirror included: nothing is read from anywhere else), on the channel of
  the install's release: V's latest revision that is not yanked, V matched by the scheme each
  release records (any spelling it holds equal: among equal revisions the one typed, else the first tag in sorted order; a
  `command` scheme takes V as written), among those signed by a trusted key (**Installs
  verify**, above). Before anything is fetched, the install is ordered
  against it by that scheme: an install already on that release is left as it is, with a note;
  one on a later release or revision is refused, naming `rollback`, as is an install whose
  version that scheme does not read. A `command` scheme cannot be ordered here: it is the
  project's own command, which runs only where the project publishes, never in an installer. So
  `--version` to another version than the install's (as written) is refused, nothing fetched
  (`<name> orders its versions with its own command, which runs only where the project
  publishes, never in an installer: whether V comes after <version>, which the install runs, is
  not known here: --unordered upgrades to it once you know it does`, fix `run the same command
  again with --unordered added (only if you checked V comes after <version>), or a plain upgrade
  (the channel's release)`), unless `--unordered` is
  given: then V is fetched and run (its `upgrade` says it does not check the order). The same
  version as written orders its revisions as above. A plain `upgrade` (no `--version`) is never
  refused so: it follows the channel, which `ship` moves only to a release the project's scheme,
  its command included, orders after the channel's. `--unordered` without `--version` is refused
  (`--unordered is for --version: …`), and is not passed on to the installer fetched.
  Otherwise the installer is pulled by the digest the manifest records
  (`<prefix>/<name>-installer@sha256:…`), written to `<dir>/.stowage-next-<random>/<short>-stow`
  (0700), and refused unless it carries that release: checked by its release manifest alone,
  so the installer of a release a newer Stowage built runs, its spec read by that installer
  (Docker and Kubernetes alike). The reads use the pull account as the
  image pulls do: on the project's registry, the `token` account, or anonymously with `none`;
  otherwise (a mirror, `docker-config`, no password) the Docker client's own login. It refuses V
  when it is not published on the channel, when any release manifest of the repository cannot be
  read (one from a newer Stowage, or with a scheme this installer does not build: it could be
  V's latest revision; run that release's installer instead), only yanked revisions are left (naming the reason),
  or the manifest records no installer; an install made with `--offline` (run the new installer
  instead); and `--offline`; and a V with no revision signed by a trusted key, or whose
  signatures cannot be read (**Installs verify**). When the fetched installer fails, it is kept (its messages name
  it); otherwise it is removed once it ran (a removal that fails is reported and leaves it).
- **Schema baselines.** A release's schema baseline is the `sql` schema-compat's `baseline`
  (absent, 0 and every other provider are baseline 1; a release without a database has none and
  is never checked). Two releases at different baselines share no schema: `upgrade` refuses
  before anything changes (no dump, no pull), naming the way across, `reset-db --new-baseline`
  (`… only with its data wiped: `<installer> reset-db --new-baseline --dir D` wipes it and installs
  <v>`); `rollback` — and so the VM's boot going back and its health gate, which then
  keeps the boot — refuses a previous release at another baseline, decided from the two releases'
  specs before any image is pulled. A baseline that does not read is logged and not checked, like
  the rest of the schema check (`the schema baseline of <v> is not known (…): not checked`). The
  baseline of another release — the one the install runs, the one it goes back to, the one a
  helm release runs, the one a VM upgrade writes — is read from its installer's `spec.json`
  alone (`database.schema_compat`, wherever any Stowage since 0.4.1 writes it), every other field
  ignored: a release an older or newer Stowage built, whose spec this one refuses whole, still
  tells it. On Kubernetes the
  baseline of the release a helm release runs is read from that release's installer (its spec
  travels in it), fetched by the tag the release records from the registry it was installed from
  and checked against this installer's keys (an installer carrying none checks no signature, as
  `upgrade --version`): `k8s upgrade` refuses another baseline, and
  `k8s reset-db --new-baseline`, run by the new release's installer, is the way across (it wipes
  the data). One that cannot be read is logged and not checked by `upgrade`. On Docker,
  `reset-db --new-baseline` (below) is the way across; on the VM, `upgrade` refuses another
  baseline before it writes the OS (`… its data cannot carry over, so it moves to <v> only with its
  data wiped: `<short>-stow reset-db --new-baseline --version <v>` wipes it and installs <v>; its OS
  is not written`; every shape refuses a crossing in these words), and the
  VM's `reset-db --new-baseline` is the way across ([VM](vm.md); `--unordered` with its
  `--version` under a `command` scheme, as `upgrade --version`'s).
- **Across Stowage versions.** The installer an install keeps is identified by its release
  manifest alone, whichever Stowage built it; its spec is read only when this Stowage reads the
  payload as its own (none is read leniently or migrated). A payload this Stowage refuses is put
  to that installer itself (`<short>-stow --help`, which reads its own payload before anything
  else, its output discarded, given 30 s), once its manifest names the release expected: one it
  reads is another Stowage's format; one that does not answer in time stops as below (`…, and
  whether that installer reads it is not known (it did not answer within 30s)`); one it does
  not read either (a spec cut short, another project's) stops `upgrade`, `rollback` and `audit` before
  anything changes (`the previous release's installer: payload …, nor does that installer read
  it (…)`, or `<short>-stow is not the installer of …`): running that release's installer again
  keeps a sound copy. Such an installer carrying no key where this Stowage looks is not taken as
  carrying none: `upgrade --version` and `audit` refuse (`the keys the install trusts cannot be
  told; run its own installer`) rather than trust this installer's keys. So an install of a release whose spec an
  older Stowage wrote in another format (a key moved since) upgrades to one this Stowage built,
  and what only that spec tells is not checked: its schema baseline, the inputs and provision hook
  returns it had that the new release drops, which are kept (`the inputs and provision hook
  returns <name> <v> removes are not known (…): kept`), and, going back, whether it reads a
  newer schema (`going back unchecked: whether <v> reads the newer schema <s> is not known:
  another Stowage built it`). The rollback barriers, the current release's own, still refuse.
- `rollback`, run by the installer the install keeps, goes back to `.stowage-prev/`: the previous
  compose files, installer, version and images; every other value stays as it is now
  (a secret the upgrade added is kept for the next upgrade). Its images are pulled before anything
  changes (as its spec names them, or, when another Stowage built it, as its record names them by
  digest: a pull that fails leaves the install as it was). The previous release is then started
  by its own installer (`starting <name> <v> (revision <r>) with its own installer: …`): on Docker
  a re-run of it (`<short>-stow --dir <dir> --no-input --no-provision`, and `--offline` for an
  install that runs loaded images: the hook is not run, and when the previous release has a hook
  the rollback ends saying so — ``the provision hook is not run on a rollback (the --no-provision
  above is the rollback's): `<short>-stow provision --dir <dir>` runs <name> <previous v>'s hook
  on the data as the newer release left it, only if that release needs it`` (`hook, if it has
  one,` when another Stowage built that release, whose spec this one does not read)), on the VM its `boot` (which
  runs the provision hook, as every boot of the VM does); a release is always started by the
  Stowage that built it. The rollback holds the install's lock until that installer runs, and
  hands it to an installer whose Stowage is 0.39.0 or later (its descriptor, named in the child's
  `STOWAGE_HANDED_LOCK`, which the child takes as the install's lock and removes from its
  environment), so no other run comes between them: the child's release of it never unlocks it,
  and the rollback holds it until the child has ended; an earlier Stowage's installer takes the
  lock anew, so it is released first. Should that start fail (another run holding the install
  meanwhile, which only an earlier Stowage's start leaves room for), the
  install already records the previous release: running its installer again starts it. The release it leaves is kept in
  `.stowage-failed/`. Like an upgrade it switches `.env` before the installer, and keeps
  `.stowage-prev/` until the end: a rollback that stopped is finished by running it again (so is
  an upgrade that stopped before it switched `.env`: the kept release's compose files, installer
  and start come back). When the database moved since the upgrade, it refuses — naming the
  dump taken before the upgrade, and the command that loads it — if a rollback barrier came since, or the previous release does not read a newer
  schema; a check that cannot run (an unreadable database, no answer) does not refuse, and says
  so. `--dry-run` pulls the previous images only when the check reads them. One install run,
  provision, upgrade, rollback or reset-db works on an install at a time, reading it under its lock; a hook or schema container a
  killed run left is refused, naming the `docker rm --force` that clears it — but one Docker only
  created and never started (a run cut off meanwhile), which the next run removes (`removed the
  container <name>, which an earlier run created and never started`). A one-shot container
  of the installer's (the provision hook, a schema or health command, a kit's run, the backup
  runner) whose run is cut off (its bound, an interrupt, the docker CLI killed by a signal) is
  removed by its name at once, under a bound of its own (30 s); one it cannot remove is named in
  the error (`the container may still be running: `docker rm --force <name>``).
- Once the stack is up, the provision hook runs (`--no-provision` skips it; `provision` runs it
  later). Each `KEY=VALUE` line it prints is recorded in `provision.env` (0600) as it arrives, and
  copied to the hook's `outputs` file (0600, `KEY=VALUE`) at the end, even when it fails; the
  terminal shows the keys and the file, never the values. A re-run of the installer runs the hook
  again. A failed hook leaves the stack running and names the command that continues it.
  One run at a time: a second is refused while one is in progress, as is a run while a stopped
  one's container is still there; a run the installer stops (timeout, interrupt, output past its
  bounds) has its container removed. `provision --set` corrects an input only the hook reads —
  one its `env` lists and the compose file never names, no route's domain, and none at all when the stack may read `.env` itself (an `env_file`; a mount of
  `.env`, of the install directory or a directory above it, or of a source with `$` or `~`, but one that is exactly a file input's `${STOWAGE_INPUT_FILE_<KEY>}` or a secret's delivered as a file `${STOWAGE_SECRET_FILE_<KEY>}`; a top-level `secrets` or `configs` entry whose `file` is such a path; a
  volume with `driver_opts`) — recorded in `.env`; or it sets a value the hook returned before or
  declares it returns (a key `provision.env` holds, or one `hooks.provision.returns` lists, that
  the install does not record), recorded in `provision.env` and handed to the next run, where an
  empty value removes the key so the hook runs without it. Both are recorded once no other run
  holds the install, before the hook runs; any other key is refused, naming the ones it takes. A
  failed hook's message names `provision --set KEY=VALUE` and the keys it returned or declares.
  Any other input is changed by a re-run with `--set`, which brings the stack up again; the
  refusal names that command.
- `secrets export --recipient age1…` (repeatable, 1 to 16 keys: classic `age1…` or post-quantum
  `age1pq1…` keys, from `age-keygen` or `age-keygen -pq`, at most 2048 bytes each, never both
  in one list: refused, naming the classic keys to replace; a refused key shows only when it
  starts `age1`, by its first 16 bytes, and anything else, an identity pasted by mistake among
  them, by its place and length alone; a list holding no post-quantum key is warned about on standard error, never refused (`warning: … encrypted to classic age keys alone (age1…): a copy taken today opens to a quantum computer later; give post-quantum keys instead (age-keygen -pq makes one, age1pq1…)`)) writes the install's secrets for a
  disaster recovery: the generated ones (a rotated secret's `KEY_NEXT` and `KEY_PREVIOUS` with
  them), the secret inputs (the Cloudflare token among them), what the provision hook returned
  (`provision.env`) and, for an install in the `internal` TLS mode, the front's local CA (its
  root's certificate and key, PEM, read from the front's data volume by a container of the
  front's image, running or not; a front that made none yet is exported without it, said, and one
  that cannot be read — Docker down, the image gone — is a warning: the secrets are exported
  without it, and a machine made again from them issues from a new root), and what else the
  install was given, which no kit gives a machine made again: `given`, as `--given` reads it
  (`project`, `inputs`: every input it records that is no secret, a route's domain and the ACME
  contact among them, but one holding its default that names another input, as
  the release installed words it, which is derived again (one its reworded default no longer gives
  is exported as recorded), and a
  file input as `stowage-file:<base64>`; `tls`: in the `byo` mode the certificate, its key and its
  CA (`cert`, `key`, `ca`), and in any mode the client CA, `client_ca`; a `byo` copy missing its
  certificate or key is a warning, the export going out without them), and how its front serves:
  `front`, its TLS mode (`tls_mode`) and, in the `acme` and `dns-cloudflare` modes, the ACME
  directory `--acme-ca` gave (`acme_ca`) and its root, PEM (`acme_ca_root`; one that cannot be read
  is a warning), as
  YAML (`project`, `export: true`, `secrets`, `provision`, `front_ca: {cert, key}`, `given: {project, inputs, tls}`, `front: {tls_mode, acme_ca, acme_ca_root}`). The file is refused when it
  comes to more than the 1 MiB `--secrets` takes (`the export comes to N bytes, and `install
  --secrets` takes 1048576 at most: its largest values are …`, each named by its section, key and
  size, never its value; the fix names the commands of the shape, as typed there: on Docker an
  input by a re-run `<short>-stow --set-file KEY=PATH --dir D` or `--set KEY=VALUE` (`--set KEY=`
  empties an optional one), TLS material by a re-run with `--cert`, `--key`, `--ca`, `--client-ca`
  or `--acme-ca-root`, a provision value by `<short>-stow provision --set KEY=VALUE --dir D`; on
  the VM the same as `sudo <short>-stow install …` and `sudo <short>-stow provision --set
  KEY=VALUE`; on Kubernetes an input by `<short>-stow k8s upgrade --set-file KEY=PATH`
  or `--set KEY=VALUE` and a provision
  value by `<short>-stow k8s provision --set KEY=VALUE`, each with the release's `--namespace`,
  `--release` and `--kube-context` — then export again). It is encrypted to those age public
  keys and ASCII-armored (a text file, to mail or paste; a backup's objects are binary age, as a
  large stream is; `age --decrypt` reads both), into `-o` (default `<name>-secrets.age`, 0600, never over a file; `-`
  for standard output). No private key is needed on the machine; keep the file off it.
  `age --decrypt -i KEY <name>-secrets.age > secrets.yaml` gives what `--secrets` takes back.
- `--secrets FILE` (`-` for standard input) makes a first install with those decrypted secrets.
  A file without `export: true` is a new install's secrets a deployment writes itself (`project`,
  `secrets`: a generated secret's value, a secret input): they are taken, as below, and the
  install is a plain one (no `made_again`, nothing awaited), which the run says (`--secrets: a new
  install's secrets (no export: true): a plain install, not made again`), with the way on for an
  export a release built with Stowage 0.48.0 or earlier wrote, which lacks the mark: the install
  made from it is a plain one, whose backups run once configured, so give it no backup settings,
  add the line `export: true` to the file, and make the machine again from it (`uninstall`
  this install, or create the VM again: `--secrets` is refused on an install that exists). `provision` or
  `front_ca` (or `given`, or `front`) in a file without the mark is refused (they come with an export's data), naming both
  ways on: the line for an export, removing them for a new install's file. An export (`export: true`) makes a
  machine made again: every generated secret the file holds is taken, not generated (one it
  lacks is generated, and the run says so); its secret inputs are given (under `--set` and
  `--answers`, over the environment); what the hook returned is written to `provision.env`
  before the stack starts, so the hook's next run is given it. Its `front` section gives the
  install its TLS mode where nothing else decides it: `--tls`, `--cert` or `--key`, and on the VM
  its settings (`vm create`'s or `vm seed`'s choice) win, and a mode the release no longer offers,
  or a loopback mode beside a domain given, is left out (each said: `--secrets: front: tls_mode M
  left out, as <the flags given | the VM's settings> decide`; a certificate given by `--cert` and
  `--key` picks `byo`, so a `byo` mode beside it is taken, not said). Its ACME directory and root
  are checked as `--acme-ca` and `--acme-ca-root` would be, a bad one left out, said (`--secrets:
  front: acme_ca left out: …`, or `acme_ca, acme_ca_root left out: …` when it holds a root; `…
  acme_ca_root left out: …` for a bad root alone), never refused. `--acme-ca` leaves out the
  directory and its root (`--secrets: front: acme_ca, acme_ca_root left out, as --acme-ca
  decides`), `--acme-ca-root` the root alone (`--secrets: front: acme_ca_root left out, as
  --acme-ca-root decides`); otherwise both are given once the mode is decided, in `acme` or
  `dns-cloudflare` (the export's mode, or the one the domains or the form pick when it was left
  out), and left out in another (`--secrets: front: acme_ca, acme_ca_root left out: the M mode
  takes no ACME directory`, naming the root only when the file holds one). Its `given` section is taken as `--given`'s is (`--set`, the environment,
  `--answers`, the TLS flags, and on the VM the settings' inputs and mode win over it, the material
  left out said under `--secrets`: a certificate, key and CA `… left out, as <the flags given |
  the VM's settings | the export's tls_mode> decide(s)`, a CA beside `--ca` `… as --ca decides`, a
  client CA beside `--client-ca` `… as --client-ca decides`),
  so a `byo` install made again serves its certificate with no flag. An input the install would
  not take is left out and said, never refused: one the release no longer declares (`--secrets:
  KEY is no input of <project> <version>: left out`) or declares for other shapes alone, and one
  the mode does not ask (`… in the M TLS mode: left out`: an input `when` names the other mode
  for, a route's domain in the loopback mode, the ACME contact outside `acme` and
  `dns-cloudflare`), judged against the mode as soon as it is known (a flag, the settings, `front`,
  a certificate picking `byo`) and again once the domains or the form decide it, before the
  inputs are checked (going back to the mode on the form gives them again where the new mode asks
  them; each left-out line is said once in the run, however often the form goes back); TLS
  material the release takes none of is left out too. `--secrets` with `--given` or `--kit` is
  refused (a program that gives an install both has the `given` section left out whole, said). An
  install in the `byo` mode (`--tls byo`, the export's `tls_mode`, or a VM seeded `--tls byo
  --await-secrets`) whose file holds no certificate and that no `--cert` gave is refused before
  anything is written (`--secrets: the install's TLS mode is byo, as <what chose it> decide(s),
  and the file holds no certificate: run the install again with --cert FILE --key FILE beside
  --secrets, or give it an export written by an install of a release built with Stowage 0.59.0
  or later, which carries the certificate`), unless the release offers no `byo` mode, which
  `--tls byo` itself is refused for; on a terminal, the certificate is asked. Those values belong to the old
  install's data, so the hook does not run on the new, empty database — not by this run, a
  re-run or a boot: the stack starts unprovisioned, `status` says a backup is awaited
  (`.stowage-restore-awaited`), and, once `backup config` has the old install's destination,
  `restore OBJECT` (`sudo <short>-stow restore OBJECT` on the VM,
  `<short>-stow restore OBJECT --dir D` on Docker) — or `restore --input FILE`, which needs no
  settings — loads it and runs the hook: the old install's backups are proven by their seals, made
  under the backup key the export carried (`STOWAGE_BACKUP_KEY`; [vm.md](vm.md), "A backup's
  seal"), and one an export without that key, or a backup without a seal, leaves unproven needs
  `--unrecorded`; a backup loaded by hand instead is followed
  by `provision`, which runs it, as it does an empty database. A file without provision values (or a
  release without a hook) awaits its data too when the release runs backups, or a secret of its has a
  `finish_check`, which has to read that data — the install says so
  — until `restore` loads it, or `provision` (which, on a release without a hook, only ends the
  wait while one is awaited, and refuses `--set`) or `reset-db` says it is the install's; a release
  with none of a hook, backups and a `finish_check` awaits nothing. While it awaits, no backup is taken (a timer's
  run and `backup run` are refused naming the way on, an upgrade takes none first): it would store
  an empty machine beside the old one's backups. While it awaits, no start waits for the stack to
  be ready (`docker compose up --detach` without `--wait`, said by the start: `not waiting for the
  stack to be ready: it awaits its data, …`) — an install, a re-run, a boot, and on Docker an
  `upgrade`, a `rollback`, `secrets rotate` or `secrets set` alike —, and a start-first service is
  replaced stop-first (no new container is judged beside the old one). So such a start succeeds
  when a service's readiness hangs on the data the backup holds (a service whose identity is in
  its data, say), unless the project's compose file makes another service wait for it (`depends_on`
  with `condition: service_healthy`): Compose itself then waits for that service to be healthy
  before it starts the one depending on it, which the install cannot change — restore the data
  first, or let that service be healthy without it. A start that fails says `the stack did not
  start`. Such a start removes neither `tls.prev/` nor a re-run's change marker
  (`.stowage-changing`), which the start that ends the wait removes (the first install's end,
  `install.finished` on the VM, is written all the same: the stack started; `restore_awaited` says
  the rest). On the VM, an upgrade while the install awaits its data is judged whole on its boot on trial, its readiness included: a stack whose readiness needs the data
  fails it, and the boot goes back to the release it replaced — restore the data first. What ends
  the wait judges the stack: `restore` brings the stack up again once the data is in and the wait
  marker gone, waiting for it to be ready (a stack that is not fails the restore, naming
  `<re-run>`, which starts it again and judges it, then `provision`; a marker it cannot remove fails
  it before the start and the hook: `restored <object> whole, but <marker> could not be removed:
  …`); `reset-db` starts the wiped stack as a first install does; and `provision` ends the wait as a
  restore does — the marker first (one it cannot remove fails it before anything starts:
  `<marker> could not be removed: …: the install still awaits its data; remove it, then run
  provision again`), then the stack starts again, waiting for it to be ready, then the hook runs on
  it. Past the marker the install no longer awaits its data, whatever fails: a stack not ready
  (`the wait for the install's data is over, but the stack did not become ready: …: \`<re-run>\`
  starts the stack again and judges it, then \`<provision>\` provisions it`) or a hook that fails
  (`… the wait for the install's data is over, the stack judged ready: \`<re-run>\` starts it
  again and runs the hook`; a restore's hook that fails names the same re-run: `restored <object>,
  but the provision hook failed: … (\`<re-run>\` runs it again)`). The change marker the unjudged
  starts left goes as a re-run's does: once the stack is up and, unless `--no-provision`, the hook
  ran — after `restore`, `provision`, `reset-db` (with `--no-provision`, once its stack is up) or
  the re-run a failed hook names; `provision` alone, on an install that no longer awaits its data,
  never removes it. A re-run after an upgrade made while
  the install awaited its data, whose start fails, says the upgrade's start was not judged (`no
  values of this release have come up judged yet: the install awaits its data, …`), naming what
  ends the wait and the rollback.
  In the `acme` and `dns-cloudflare` TLS modes,
  while a release that runs backups awaits its data, the front waits too: the stack starts
  without it (`--scale stowage-front=0`, said by the start), so it asks its ACME CA for no
  certificate before `restore` puts back the ACME account and certificates the backup holds (every
  backup takes them in those modes; see "The front's certificates" under the installer on the
  Kairos VM, which a Docker install's backups follow), and starts with the stack once the restore
  is done — or once `provision` or `reset-db` ends the wait, asking its CA then (the start's line
  ends `; the front waits for the restore, …` with no URL while it waits; a failed start of the
  front by `provision` names the installer's re-run, which starts the stack, the front with it:
  the wait is over, and a front that ran is never held again). A rehearsal of a
  recovery on a throwaway machine runs its install with `--acme-ca` pointing at a staging ACME
  directory (Let's Encrypt's: `https://acme-staging-v02.api.letsencrypt.org/directory`), so it
  never spends the production CA's 5 duplicate certificates a week. `status --json` says `made_again` for every
  install made by `--secrets` from an export. The front's
  local CA the file holds is recorded (`.stowage-front-ca`, 0600) for an install in the
  `internal` mode (in another, it is left out, said), and put in the front's data volume before
  the front first starts: a front container already there is removed, the root and its key
  written, the intermediate and the certificates an earlier root issued deleted (Caddy makes them
  again from the root), then the record deleted; a start that fails before keeps it, and the
  next start (a re-run) does it. So every client that trusted the old root (a browser, a
  service `publish_ca` gives it to) still trusts the new machine. A P-384 or P-521 root signs
  the leaves itself, any other root (a P-256 one) through Caddy's intermediate (see `internal`
  below). Refused: a file still encrypted,
  one of another project, an unknown field, `provision`, `front_ca`, `given` or `front` without `export: true`, over 1 MiB, a `front`
  without `tls_mode`, with `acme_ca_root` and no `acme_ca`, or with `acme_ca` outside `acme` and
  `dns-cloudflare`, a `given`
  section refused as `--given`'s file is (of another project, holding nothing, a `cert` without
  its `key` or a `ca` without its `cert`), a `front_ca` whose certificate is not a
  CA's or whose key is not its own, and `--secrets` on an install that
  exists (it keeps its own). A key that is no secret of the release is left out, and said.
  Docker and the Kairos VM; on Kubernetes, `k8s secrets export` writes the same file and `k8s
  install --secrets` takes it (see [kubernetes](kubernetes.md)), so a file restores on any shape.
- `secrets rotate KEY` replaces a generated secret whose spec entry has `rotation: true` (a key
  that is no secret of the release is refused, naming them) in three passes, each recorded in `.env` and
  followed by the stack brought up again (the services reading a changed value are recreated)
  and the provision hook run, under the install's lock:
  - `--stage` records a new value as `KEY_NEXT`, which the services accept and do not use
    (refused while one is staged, or while `KEY_PREVIOUS` holds one: finish first);
  - without a flag, `KEY_NEXT` becomes `KEY`, the old value is kept as `KEY_PREVIOUS` (still
    accepted) and `KEY_NEXT` is emptied (refused when nothing is staged);
  - `--finish` empties `KEY_PREVIOUS`; with it empty already, it changes nothing and succeeds. A
    secret whose spec entry has a `finish_check` asks the release first, and keeps the value on any
    answer but yes (see "The finish check" below).
  `--finish` while a new value is staged is refused. A pass run again once its state is recorded
  (its restart failed) changes nothing and brings the stack up again. Between two passes every
  service runs with both values it may meet, so none refuses the other age's tokens. `KEY_NEXT` and `KEY_PREVIOUS` are recorded empty from the first install (or the
  upgrade that adds the secret); the compose file passes them to the services that check the
  value. `KEY_ACCEPTED` is recorded with them, the one of the two that holds a value (`KEY_NEXT`
  while one is staged, else `KEY_PREVIOUS`; empty outside a rotation, as the two are never both
  set), each pass and each upgrade writing it again: a service that accepts one more value beside
  `KEY` reads `${KEY_ACCEPTED}` alone. It is a secret, as the two are.
- **The finish check** (`finish_check: { image, cmd, env }` on a secret with `rotation: true`): for a
  key that data is encrypted with, only the project knows when nothing needs the old value any more.
  `secrets rotate KEY --finish` runs the check before it records anything, under the install's lock,
  on every shape: a one-shot container of the release's image, confined as a handoff's `check` is (see
  [kits](kits.md)), on the project's `default` network beside the running stack, for 30 minutes at
  most. It gets the values Stowage provides, each route's URL and the keys its `env` lists (an input, a
  secret or a safe default, never `KEY_PREVIOUS`: what does not read with `KEY` still needs the old
  value), a file input or a secret delivered as a file as its file. Its exit status answers:
  - 0: nothing needs the previous value, and `--finish` goes on;
  - 2: it could not tell; any other below 125: still needed. Either way `--finish` is refused (exit 3;
    on the VM, where the host daemon's job runs it, the job fails: `rotate failed: KEY_PREVIOUS is
    kept: …`, exit 1) with nothing changed, quoting the last line the check wrote on standard error (300 characters at most):
    `KEY_PREVIOUS is kept: its finish_check (exit 1) says it is still needed: 12 values left;
    `<short>-stow secrets rotate KEY --finish --dir D` asks again`.
  A check that does not run to its end, its command not found or killed included (exit status 125 and
  above), or its pod stopped (its deadline, an eviction, whatever its exit status), is an error (`KEY_PREVIOUS is kept, as its finish_check did not
  run to its end: …`, exit 1), and nothing changed either. A container Docker could not start may exit 1,
  as a check that refuses: the line quoted is then Docker's. Write nothing on standard output: Docker
  throws it away, and a Kubernetes pod has one log for both, printed and quoted whole. It does not run
  when `--finish` is refused for its order or has nothing to drop. An install that awaits its data
  (made again by `--secrets`, not restored) refuses a checked `--finish`: the backup to come may need
  the old value. No flag passes over the check, and no new rotation starts while it refuses: a check
  whose remaining values read with neither key exits 0, as the old key would not bring them back. A
  backup taken before the data was encrypted again still needs the old value: keep a `secrets export`
  made before the rotation as long as such a backup is kept.
- `secrets rotate KEY` replaces a generated secret whose spec entry has `replace: true` (the
  publisher's word that nothing the data keeps is made with it: a session signing key, an
  internal client secret, one delivered as a file) in one pass, without `--stage` or `--finish`
  (refused, `KEY has replace: true: `<short>-stow secrets rotate KEY` replaces it in one pass,
  without --stage or --finish`): a new value made by its `gen`, recorded in `.env` (a file
  secret's file written at a new path, the old one removed once the stack started), then the
  stack brought up again (the services reading it are recreated) and the provision hook run,
  under the install's lock; the value is never printed, and `secrets export` carries it from then
  on. Nothing of the old value is kept, so whatever was made with it no longer matches: it asks
  first on a terminal (`--accessible`: a plain line prompt), `--yes` confirms without asking,
  `--no-input` never asks (without `--yes`, refused), and without a terminal and `--yes` it is
  refused before anything changes (`secrets rotate KEY
  replaces it at once and asks first, and there is no terminal to answer: give --yes`);
  `secrets export` first keeps the old value. It asks only once its own checks passed (an install
  in `--dir`, the key's way). A secret with neither `rotation: true` nor `replace: true` is
  refused, naming those with one (`KEY has neither rotation: true nor replace: true: its release
  lets `secrets rotate` change it in no way (rotated or replaced: …)`); `--yes` or `--accessible`
  on a secret of three passes is refused (`--yes and --accessible confirm the one pass of a
  secret with replace: true, which KEY is not: leave them out`). A run again after a failed start
  makes another value. `secrets rotate` is there only when a secret takes it (`--stage` and
  `--finish` only with a secret of `rotation: true`, `--yes` and `--accessible` only with one of
  `replace: true`), and `secrets --help` names only the verbs there. Docker and the Kairos VM;
  `k8s secrets rotate` has the three passes alone, and refuses a `replace: true` secret saying so.
- `secrets set KEY` records a value the operator chooses for a generated secret whose spec entry
  has `settable: true` (any other is refused, naming the ones that have it): a login's password,
  a local identity provider's user, set to a known value or reset after a leak. The value is read
  from standard input, one trailing line break dropped (`printf '%s\n' "$pw" | … secrets set
  KEY`), or asked, unechoed, when standard input is a terminal (`--accessible`: a plain line
  prompt; without a terminal to ask on, it is refused, naming that pipe); never an argument. Refused before anything changes: an empty value, one over 4096
  bytes, one `.env` cannot hold (a single quote, a line break, a trailing backslash), and, for a
  front route's login password (`basic_auth.secret`), one over the 72 bytes bcrypt takes. It is
  recorded in `.env`, then the stack is brought up again as for a changed input (the services
  reading it are recreated, a login's hash made again) and the provision hook run, under the
  install's lock; the value is never printed. The same value again records nothing and brings
  the stack up again. `secrets export` carries it from then on. A secret the database or the
  data was made with (a database password, an encryption key) is never `settable`: the
  database keeps the password it was created with (lint refuses `settable` on a secret the
  database's service reads, as it refuses `replace` and `rotation` there (what it reads: see
  `secrets[]` in the [spec](spec.md), an `env_file` reading every key): `secrets[N].settable: KEY
  is read by the database's service …`). Docker and the Kairos VM; on Kubernetes,
  not yet.
- `secrets show KEY` prints the value the install records for a secret with `settable: true` (a
  login an operator signs in with; any other is refused, naming the ones that have it), one line
  on standard output, which must be a terminal: into a pipe or a file it is refused before the
  value is read, so it never lands in a log or a script's output (`secrets export` carries the
  secrets off the machine, encrypted). On Docker it reads `.env`, so it needs the user that can
  (root, for an install under `/opt`); on the VM the host daemon answers it on the operator's
  socket alone (`POST /v1/secrets/show {"key"}` → `{"value"}`, never logged; 400 for a key that is
  not settable, 404 for one the install does not record, 409 for an install running another
  release than the OS's); on Kubernetes (`k8s secrets show KEY`) it reads the release's Secret
  `<release>-stowage` (`<release>-stowage-secret-files` for a secret delivered as a file). Each
  shape shows only with the installer of the release the install runs (another is refused,
  naming the one to use), whose spec says which secrets are settable. The verb is there only when the spec has a settable secret, and an
  install's, a re-run's and an upgrade's closing report then names them on a `logins` line with
  the command that shows one (`<short>-stow secrets show KEY --dir D`, `sudo <short>-stow secrets
  show KEY` on the VM, `<short>-stow k8s secrets show KEY …` on Kubernetes).
- `reset-db` takes the install back to its first setup, run by the installer of the release it
  runs (another is refused, naming the one to use). It refuses, before anything changes, a
  `data.reset` volume the release's compose file does not declare at top level, declares
  `external` or names with an interpolation (`name: ${…}`), and an install whose `.env` does not name its Compose project (above). It stops the stack
  (`docker compose down`), deletes the Docker volumes of the `data.reset` volumes (found by their
  Compose project and volume labels, or one Compose adopted without them by the name Compose gives
  it, `<project>_<key>` or the compose `name:`, when a container of the stack (read before `down`)
  mounts it — one of that name another Compose project owns, or one no container of the stack
  mounts, is refused, never deleted; one never created is named, not an error, and a lookup that fails
  otherwise fails the run; the `keep_on_reset` ones and the front's stay), deletes `provision.env`, the
  hook's `outputs` file and `.stowage-restore-awaited` (the restored values gone, nothing awaits a
  backup), then starts the stack — which migrates an empty database — and runs the
  provision hook as on a first install, from the values `.env` records (unchanged: secrets,
  inputs, TLS, ports). Nothing is dumped first, and the service is down meanwhile. It asks on a
  terminal (default no), without holding the install's lock, then checks again under it; without
  a terminal, or with `--no-input`, it refuses unless `--yes`.
  `--dry-run` prints what it would delete. A `data.reset` that names nothing is refused. It holds
  the install's lifecycle lock; one that stops after the stack went down is finished by running
  it again.
- `reset-db --new-baseline`, run by the installer of a later release at another schema baseline
  than the one the install runs, crosses it: it checks as `upgrade` does (the release the
  install runs read from the installer it keeps; every refusal of the upgrade — front, ports,
  hook, an upgrade that stopped, Docker, the L4 routes — before the question, and again under
  the lock after it; the inputs this release adds asked as an upgrade asks them, its images
  fetched), then wipes the data as `reset-db` does — the stack
  down, the `data.reset` volumes deleted, what the hook returned forgotten, nothing dumped — and
  installs this release with the values `.env` records, provisioned afresh. `.stowage-prev/` and
  `.stowage-failed/` go only once the wipe is done (a wipe that fails leaves them), and with the
  `.env` switch the install records the releases it crossed from and to in `.stowage-crossed`
  (`<from version> <revision> <to version> <revision>`), which the next upgrade removes. A new release naming
  no volume in `data.reset` crosses all the same when the old one names some. No release is kept to
  go back to: `.stowage-prev/` and `.stowage-failed/` are removed. It refuses, before anything changes, the
  release it carries (`… already runs <name> <v> (revision <r>): --new-baseline installs another
  release, which this installer does not carry; reset-db without it wipes this one`), an earlier
  release, a release at the same baseline (`… --new-baseline only crosses a baseline; `<installer>
  upgrade --dir D` moves it`) and a baseline that cannot be told (`the schema baseline of <name>
  <v>, which the install runs, cannot be told (the log says why): --new-baseline never wipes on a
  guess`). It wipes the `data.reset` volumes of both releases — the one the install runs, whose
  stack holds the data (read from the installer it keeps, its `data.reset`, compose file and
  provision outputs file alone when another Stowage built it; one that does not tell what to
  wipe is refused), and this one's, but for a volume this release keeps on a reset
  (`keep_on_reset`), which is kept whatever the old one said; it forgets both releases'
  provision outputs files. Neither
  naming a volume is refused (`… --new-baseline has nothing to wipe`).
  It asks as `reset-db` does (`… then install <name> <v>, at the new schema baseline,
  with the same values`); `--dry-run` prints that and changes nothing. An install that moved to
  another release after the answer is refused, nothing wiped. Should the new release not come up,
  the error names the re-run that starts it again: its data is already wiped.
- The front is the Caddy Stowage adds (`stowage-front`), the release's `front` image. An
  installer refuses a release of a project with a front that records no front image. `STOWAGE_TLS_MODE` records how it serves.
  It runs confined, as every service Stowage adds: as a user of its own (uid and gid 65532, or the
  `data.volumes.<V>.uid` of the volume `publish_ca` names, which it writes in), with no capability
  (`cap_drop: [ALL]`), `no-new-privileges`, a read-only root filesystem, `/tmp` and `/config` (each
  a `tmpfs`; Caddy never persists its configuration: `persist_config off`) its only writable
  paths besides its volume `stowage-front-data` and the published CA's; it binds 80 and 443 in its
  container as its network namespace lets any user (`net.ipv4.ip_unprivileged_port_start: 0`, as
  Docker's engines set by default). It mounts nothing of the install directory but
  `stowage-front-client-ca/` and `stowage-front-acme-ca/` (each 0755, its file 0644, whatever the umask): it reads its
  configuration and a `byo` certificate from its own volume, where each start copies them. Each
  start, before the stack's containers are made when the front's volumes are there and no volume
  awaits its uid (after, when one is not, `up --no-start` making it, or after the volumes are
  given their uids), runs the front's image as the front's user with no
  capability (`docker run --rm -i --pull never --network none --read-only --user <uid>:<uid>
  --cap-drop ALL --security-opt no-new-privileges:true`), given on its standard input a tar of
  the Caddyfile (`<dir>/stowage-front.Caddyfile`, 0600: it holds the logins' hashes) and, with
  `byo`, the certificate's files (`<dir>/tls/`; a `byo` install whose `<dir>/tls/cert.pem` or
  `key.pem` is gone is refused: `the byo certificate's copy is gone (…): a re-run with --cert FILE --key FILE
  gives the front one`): it unpacks them into `/data/.stowage-in` and renames them to
  `/data/stowage-Caddyfile` and `/data/stowage-tls/` (0600 and 0700, a copy no longer given
  removed), all as that user, so no link in its volume leads a write anywhere that user could
  not write — unless it finds what it cannot do (below), which it says before writing anything.
  A running front of another user (an older release's ran as root, or one whose inspection
  fails) is then stopped (`stopping the front before giving its volume to its user`) and the
  volume judged again (unless that first run refused it). Only for what that run says it cannot do does root run, the front stopped
  first, with the capabilities to change owners and
  reach and remove the files it changes alone (`--user 0 --cap-drop ALL --cap-add CHOWN
  --cap-add FOWNER --cap-add DAC_OVERRIDE --cap-add DAC_READ_SEARCH`, off the network, its root
  read-only): when a file in `stowage-front-data` is another user's (a volume an older front
  filled as root, or one of another uid) it gives the volume to the front's user (`chown -hR`,
  no link followed), and the user's run takes the files again; and when the published CA's
  volume's directory is root's (as Docker makes a volume an image puts nothing in), it gives the
  front's user that directory alone (the files in it stay as they are; the front's temporary copy
  `.ca.crt` an interrupted earlier one left removed). A directory another user holds — a
  service's image made it so, or an earlier release's front ran as another uid there — is refused
  by the user's run, before it writes anything — the first run, before the front is stopped, or
  the run judging again after a front of another user was stopped (the start-first services,
  started first, and the stack's containers when they were made first, as above, stay as that
  made them) — (`front.publish_ca.volume: the volume <V>'s directory belongs to uid <N>, not the
  front's (<uid>), which writes its CA there as its own user`, exit 3), the fix naming the
  operator's way out when the volume's services write nothing there (`docker run --rm --user 0
  --entrypoint chown -v <volume>:/v <front image> <uid>:<uid> /v`) and the project's
  (`data.volumes.<V>.uid: <N>`, the uid holding it, which the front then runs as — offered where the
  project declares no uid for the volume). The user's
  run removes the front's temporary copy (`.ca.crt`) another user holds in a directory that is its
  own (an interrupted earlier front's, run as root; one its own user holds, the front overwrites).
  Whether the front's volumes are there is `docker volume inspect`'s answer. A
  front the step stopped (once its volume is to change hands) stays stopped when the start fails,
  as a failed start leaves its stack, until a start whose error's fix is applied.
  Any other failure fails the start (`giving the front its files: …`, `giving the front its
  volumes: …` — a file of another user's, or the CA's directory, still there after root's run
  among them —, `the front's container: …` when the engine cannot list it, `the front's volume
  <volume>: …` when it cannot say whether a volume is there). A local CA `install --secrets`
  restores is written into the volume after that step, as the front's user. The front's image
  holds `/data` and `/config` as its
  user's (built with BuildKit, as `ship` builds it); each start's step is what guarantees the
  volume's owner. In `internal` mode the local CA's root is never put in the front's own trust
  store (`skip_install_trust`), and the local CA is the issuer of every certificate (`cert_issuer
  internal`, importing `stowage-*.caddy` from the local CA's directory); `secrets export` reads the local CA as root with
  `DAC_READ_SEARCH` alone. A front of L4 routes alone in `acme` mode, which publishes HTTP alone,
  turns off the TLS-ALPN challenge (`cert_issuer acme { disable_tlsalpn_challenge }`).
  The front's host ports are those something serves on, published by Docker and opened by the
  VM's firewall alike: HTTP's and HTTPS's with a front route in a TLS mode; HTTP's alone for a
  front of L4 routes alone in `acme` mode (Let's Encrypt's HTTP-01 challenge for their
  certificates); neither otherwise (`--http-port` and `--https-port` are still recorded, and
  checked free only once something serves on them: an install's, a re-run's moving to such a
  mode and an upgrade whose release serves them first, which refuses ports held on the host,
  naming the re-run that moves them).
  On each route, in this order:
  - `allow_input`: a source address the input's list (IP addresses and CIDRs, separated by commas
    or spaces) does not hold gets 403 — everyone while it is empty. The source is the address the
    front sees: through Docker's published ports, a client on another host keeps its own, while
    this machine's own requests may come from the Docker bridge's gateway. So does every IPv6
    client while the stack's IPv6 is off (no `--ipv6`): Docker's userland proxy hands it to the
    front as the gateway of the stack's network. On a host with a global IPv6 address, an
    install, re-run or upgrade with IPv6 off warns, once the stack is up, of each list holding
    that gateway, read from the stack's default network (`warning: route R: K=…: S holds the stack
    network's gateway G, as which every IPv6 client passes …: install --ipv6, or list narrower
    sources`, S the list's source that holds it); when the gateway cannot be read, of each list
    overlapping Docker's default pools, `172.16.0.0/12` or `192.168.0.0/16` (`…: S holds an
    address of Docker's default pools, as which …`).
  - `basic_auth: { user, secret }`: the client logs in, as the user named (1 to 64 letters,
    digits, `.`, `_` or `-`) with the password the key `secret` names holds — a spec `secrets:`
    key (one with `rotation` is refused: the front holds one password) or a `secret: true`
    input; lint refuses any other key, and `basic_auth` beside `forward_auth` on one route.
    Caddy's `basic_auth` answers 401 without the login; the request's `Authorization` header is
    then removed, so the upstream never sees the password. The Caddyfile holds the password's
    bcrypt hash (cost 10), which `<dir>/.stowage-front-logins` (0600) keeps by route and makes
    again only when the password changes (a new hash would change the front's configuration,
    and restart it, at every start). While the password is empty, or longer than the 72 bytes
    bcrypt takes, the route answers 403 to everyone (the second logged at each start: `route R's
    password (K) is N bytes, over the 72 bcrypt takes …`); an input holding one is checked when
    given, and refused over 72 bytes. On Kubernetes the chart's ingress serves the routes: Stowage asks for no login
    there.
  - `strip_headers` are removed, whatever the client sent, and so are the headers
    `forward_auth.copy_headers` lists (even while forward auth is off), so a client never forges
    one on that route. Another route to the same upstream strips only its own: `lint` warns of each
    one that leaves such a header in place, and of a TCP L4 route there, which the front strips
    nothing from.
  - `forward_auth`: each request is first sent to an authentication service, which is one of:
    - `service: <service>:<port>`, a service of the stack's the publisher names: always asked,
      with no input, so no install serves the route without it; one that restarts is waited for
      5 s, as an upstream is, and one that stays down is answered 502, never passed.
    - `address_input`, an input the operator gives the address in. While it is empty the route is
      served **without authentication**; with `required: true` it answers 403 to everyone instead
      (the input is then not `advanced`).

    It is asked at the path `uri` gives (`/identity/web`, the publisher's: one service tells
    its routes apart by it), or beside `address_input` the one `uri_input`'s value gives, `/` with
    neither, never with the client's own query (the service reads that in `X-Forwarded-Uri`). An address
    given is (`[http[s]://]host[:port]`, an IPv6 address bracketed, `[fd00::1]:9091`, neither zoned nor
    IPv4-mapped — one outside the stack needs `--ipv6`, the front's network otherwise having no
    IPv6). Caddy's `forward_auth` asks it; its non-2xx answer is the client's, and on a
    2xx the headers `copy_headers` lists are taken from its answer onto the request.
  - The upstream serves. An upstream the front cannot reach is tried again for 5 s (Caddy's
    `lb_try_duration`), its name resolved at each try: a container that stops — a restart, a
    start-first overlap's old one — costs a request a wait, not an error (a `GET` is also tried
    again after the connection failed; another method only when it could not connect).
  - What the upstream (and the `forward_auth` service) reads of the client: `X-Forwarded-For` is
    the address the front's connection comes from, alone — a value the client sent is replaced,
    never appended to, as the front trusts no proxy (no `trusted_proxies`); `X-Forwarded-Proto` is
    the scheme the client reached the front by (`https` in a TLS mode, `http` in loopback mode),
    and `X-Forwarded-Host` the `Host` it asked for, each replacing the client's too (the
    `forward_auth` service also gets `X-Forwarded-Method` and `X-Forwarded-Uri`, the request's).
    `Host` is passed as the client sent it. Any other header the client sends (`Forwarded`, `X-Real-IP`)
    reaches the upstream as it is, unless `strip_headers` lists it: an upstream reads its client's
    address from `X-Forwarded-For` alone, and trusts it only from the front. The address is the
    one the front sees, as `allow_input` judges it: a client on another host keeps its own through
    the published ports; this machine's own requests may come from the stack network's gateway;
    and without `--ipv6` every IPv6 client is that gateway's IPv4 address (Docker's userland
    proxy). A client on the stack's network is its container's address. The VM runs this front,
    with `vm create --ipv6`; on Kubernetes the chart's ingress serves the routes, and what it
    forwards is the ingress controller's: Stowage promises nothing there.
  The values are checked when given (an address, a path `/…`, IPs and CIDRs) and written into
  the Caddyfile, so a change is a re-run's `--set`.
- `publish_ca: { volume: V }`: the front copies the CA its certificates chain to into the
  project's volume `V` as `ca.crt` (0644), for the services that mount it (read-only) to trust:
  with `internal` the local CA's root (as soon as Caddy made it), with `byo` the `--ca FILE`
  given (PEM certificates, one of which the certificate's chain must end at; copied into
  `<dir>/tls/ca.pem`). The front writes it as its user: the volume's `data.volumes.<V>.uid` when the
  project gives one (lint refuses `0`: the front never runs as root), else 65532, given the
  volume's directory at each start. The allowlist takes no IPv6 zone (`%eth0`). In the other modes, and with `byo` without `--ca`, it removes `ca.crt`.
  `--ca` is refused outside `byo` and for a project without `publish_ca`.
- `client_auth: true` on a route (or `tls.client_auth` on an L4 route the front terminates TLS
  on, which closes the connection where a front route answers 403, and counts as such a route
  for `--client-ca` and the messages below): the front requires a client certificate on its domain, one
  chaining to the install's client CA, and verifies it (Caddy's `client_auth`, `mode
  require_and_verify`), before anything else the route does; the TLS handshake of a client
  without one fails. Caddy then also refuses a request whose `Host` is not the domain the TLS
  handshake named (421). `--client-ca FILE` gives the CA (PEM CA certificates, one at least, and
  nothing else: a private key, a certificate that is not a CA's, text after the certificates, or
  no certificate is refused, naming the file), its certificates alone copied (encoded again) into
  `<dir>/stowage-front-client-ca/ca.pem` (0644), that directory mounted read-only into the front, whose configuration digest it enters (a new CA recreates the front);
  a re-run's `--client-ca` replaces it, `--client-ca none` removes it; a file there that holds no
  CA certificate any more is taken as none, and said (`<file> <why>: <routes> refuse(s)
  everyone`). Until one is given — `vm
  create` takes none: give it to the VM's `install` over SSH — the route answers 403 to everyone,
  and the install says so (`<routes> refuse(s) everyone until --client-ca FILE gives the CA their
  client certificates chain to`); in loopback mode, whose plain HTTP carries no client
  certificate, it always does (`<routes> refuse(s) everyone in loopback mode`), a client CA given
  being kept for a TLS install. The other routes are left as they are. `--client-ca` is refused
  for a project without such a route (`--client-ca: no route of <name> asks for a client
  certificate (client_auth)`). On Kubernetes the chart's ingress serves the routes: Stowage asks
  for no client certificate there.
- In a TLS mode each route's domain is an alias of the front on the stack's default network
  (`stowage-front.yaml`'s `networks.default.aliases`), whatever the front's ports: a service
  calling a route by its URL, as its clients do (an identity provider's issuer URL), reaches the
  front, on 443 in its container or on the URL's moved port, which it serves too. On the VM an L4
  route's service, on the host's network where that alias is not, maps each route's domain to
  `127.0.0.1` instead (`extra_hosts: <domain>:127.0.0.1`), where the front publishes its ports
  (on every address: `services.<name>.front_hosts: host-gateway` maps them to Docker's
  `host-gateway` address instead, `none` maps none, as for a service of `host_network`);
  with `acme` on a moved `--https-port` its URLs name 443, which nothing on the VM holds (unless an
  L4 route does, the URLs then naming the moved port), so it reaches a route by name only through
  the operator's forward.
  The domain of an L4 route the front terminates TLS on is an alias of the front too: the front
  also listens, in its container, on the route's own port, so a service dialing `<domain>:<port>`
  as the route's clients do reaches it straight, over the same TLS, its `allow_input` and
  `client_auth` holding there too (the source is then the service's own address on the stack's
  network: a route with an allowlist that leaves it out closes it). A domain is left to the
  address it has outside, as without a front, when a route on it cannot be answered at its port
  inside — 80, 443 or the front's public HTTPS port, which its sites hold, or a port of 20000 up the
  front holds for another L4 route —, or when it is also the address (`address_input`) of an L4
  route passed through to its service, which the front does not listen for; a front route's domain is
  always the front's. A service on the host's network is given an L4 route's domain at `127.0.0.1`
  likewise, but one of a route bound to an address (`bind_input`). A compose service whose alias on
  the default network is the input of a domain that is the front's there, in a TLS mode the project
  offers and at its default HTTPS port, is refused by `lint` (`${KEY}`, `$KEY` or `${KEY:-…}` alone: `auth.${KEY}` is another name; `<compose>:
  services.<name>.networks.default.aliases: ${KEY} is the front's name on that network (…)`), as Docker would
  answer the name with either container.
- Loopback mode (`none`, the default when the project offers it and no domain is given): each
  route on its own port of a 127.x address, plain HTTP, a route with a `path` serving its prefix
  alone there (another path answers 404), its URL `http://<address>:<port><path>`;
  `loopback_env` relaxes safe defaults.
- L4 routes (`l4.routes`): in every mode, loopback included, each route's host port is published
  on every address to its upstream, over its protocol, in the front's compose file
  (`stowage-front.yaml`; compose adds it to the service's own); the front never sees that traffic.
  A route with a `bind_input` whose input holds an address is published on that address alone
  (`host_ip`), so installs on one host can hold one port on different addresses; the input is
  `advanced` (never asked: `--set`, `--answers` or the VM's settings give it; a re-run giving it
  empty publishes on every address again, as does an unspecified address, `0.0.0.0` or `::`), and
  its value must be an IP address without a zone (`"<v>" is not an IP address without a zone`; an
  IPv4-mapped IPv6 address is its IPv4 address). The port is then probed on that address alone,
  and an upgrade counts the port the stack publishes there as its own (the address an upgrade's
  `--set` or `--answers` gives a route the release adds included; an address the stack holds the
  port on, there or on every address, is never probed; the wildcard always is). A re-run
  changing a route's address probes the port at the new one the same way. The address must be
  one of the host's (when the host's addresses can be listed; any of 127.0.0.0/8 when the host
  lists an IPv4 loopback address, as Linux answers on all of them): an install, a re-run or an upgrade
  refuses another (`<v> (<KEY>, the L4 route <name>'s address) is not an address of this
  host`).
  With `--ipv6`, Docker forwards them over IPv6 too. A route with an `address_input` gets
  `STOWAGE_L4_<ROUTE>` = `<the input's value>:<port>` (an IPv6 address bracketed,
  `[fd00::7]:7443`), recorded in `.env` and empty while the input is; the address is never
  guessed (behind NAT the host's own is not the one clients dial). A first install refuses a
  route's port a process of the host already holds — a TCP port one listens on, a UDP port a
  socket is bound to on any address, probed as Docker binds it, on the wildcard addresses (a
  port below the unprivileged ones, the installer run as a user, is not checked); a route to a
  service on the host's network (`host_network`, and every route on the VM), which no one
  publishes, is probed where that service binds, over its protocol: the host's addresses and the
  loopback's `127.0.0.1` and `::1`, never the wildcard (so a local resolver's stub on
  `127.0.0.53:53` keeps no DNS service from the host's addresses) — (`port(s) 7443 (data,
  held on 0.0.0.0) already in use on this host: the project's L4 routes publish them`, naming the
  addresses the kernel's socket tables, `/proc/net`, show holding the port — every one when the
  wildcard was probed, else those probed and the wildcard; `ss -lntup` names the process) — and so does an upgrade for a route the
  stack does not publish already; an install, re-run or upgrade refuses front ports on one of them
  (an upgrade's refusal says to move the front with a re-run of the installer the install runs,
  then upgrade) (`the front's https port 7443 is the L4 route data's: choose another with
  --https-port`, `--http-port`, or `--ports` in loopback mode). Stowage never probes them: the
  stack's health is the `health` provider's. On Docker the host's firewall is its operator's: a
  route's `allow_input` holds once the operator consents (`tune --apply`, see "A Docker host's
  gateway" under `tune`; a route to a service on the host's network in the install's input table,
  below), and the end of an install, re-run or upgrade logs each one's exposure
  (`L4 route echo: tcp/17007 on every address, open to whoever reaches this host`; with an
  allowlist `… open to whoever reaches this host: ECHO_SOURCES's sources hold once `<short>-stow
  tune --apply` consents`, consented but not held (no start as root applied it since this
  release or these values, or the last one failed on it) `… open to whoever reaches this host:
  ECHO_SOURCES's list is not held yet: a start as root applies it, on IPv4 alone (consented;
  `status` says what the last one did)`, held once such a start brought the stack up `… on IPv4's every
  address, from the IPv4 sources ECHO_SOURCES holds (the install's chain in DOCKER-USER, applied
  by each start as root)`; on one address `on 192.0.2.7 alone`), as `status` says it; on the VM the firewall
  opens each route's port, from its `allow_input`'s sources alone when it has one (see "The
  firewall" under the installer on the Kairos VM).
- L4 routes the front terminates TLS on (`l4.routes[].tls`): the route's port is the front's,
  published (on its bind address when it has one) to a port of the front's container of its own
  (20000 plus the route's index among `l4.routes`, apart from the front's 80, 443 and loopback
  ports), never the upstream's; in a TLS mode the front listens in its container on the route's
  own port too, for the stack's services (the alias above). The front (Caddy's `layer4` app, from caddy-l4, in the same image) closes
  a source the route's `allow_input` does not hold before any handshake (every source while the
  list is empty; it is the front's on every shape, never the host's firewall, so a Docker host's
  route needs no `tune --apply` consent and its port is published on every family; without
  `--ipv6` an IPv6 client reaches it as the stack network's IPv4 gateway, a list holding which
  is warned, as a front route's), then terminates TLS with the certificate Caddy holds for the
  route's domain — a client sending no server name (SNI) given it too, a domain no front route
  serves being a site of the front's of its own that answers 404 over HTTPS, so Caddy obtains,
  renews and stores its certificate as a route's (`acme`'s challenges on the front's ports 80 and
  443; `byo`'s certificate must cover it: an install, a re-run and an upgrade refuse one that
  does not, naming the domain and the route) —, selects the route's `alpn` protocols alone in the
  handshake (none without: Caddy's own `h2` and `http/1.1` would answer for an upstream that never
  negotiated them; a front terminating such a route starts from its Caddyfile adapted to JSON,
  where an empty list can be written: a front whose adapted configuration still names
  `stowage-no-alpn` stops with `stowage-no-alpn left in /tmp/stowage-caddy.json: the front's ALPN
  cannot be cleared`, never serving it), closes a client that has not ended its handshake in 60
  seconds, requires with `client_auth` a client certificate
  the install's `--client-ca` issued (everyone closed while none was given), and forwards the
  plaintext stream to the upstream by its name (on the VM, the host's gateway). The domain is
  asked as a front route's (`Domain for <route>`); an upgrade to a release adding a route or its
  `tls` refuses a domain nothing gives (`… whose domain KEY nothing gives: --set KEY=<domain>`).
  In loopback mode the front passes the stream in the clear on the loopback address alone
  (`STOWAGE_LOOPBACK_ADDRESS`, never every address): TLS and the sources are the proxy's in front
  of the install's — the route takes no allowlist there, as the front would see every client as the
  stack network's gateway —, and a route with `client_auth` closes everyone, as plain TCP carries
  no certificate. `status`
  and the end of an install say it (`db  tcp/7443 · on every address, TLS by the front for
  db.example.com, from the sources DB_SOURCES holds (the front closes any other)`; in loopback
  mode `· on the loopback address alone, in the clear: TLS and the sources are the proxy's in
  front of this install`), on the VM
  `on the interfaces <roles> alone` for a route opened on its `interfaces`, and a route the front
  closes to everyone as such (`closed to every source: …`: its allowlist empty, its domain empty,
  a client certificate asked with no client CA held — none given, or a file holding no CA
  certificate — or in loopback mode, which carries none), by the same rule the front applies; a
  client CA that cannot be read is `unknown: the client CA cannot be read: …`. On the VM the firewall opens the route's port from every source (none in loopback
  mode), and the upstream's port from the stack's bridges alone; the upstream still runs on the
  host's network, on a port other than the route's.
- L4 routes on the VM: each route's service runs on the host's network (`network_mode: host` in
  `stowage-content.yaml`), so no Docker port publishing, NAT, bridge or virtual interface sits
  between its clients and it: it listens on the route's port itself (lint refuses another
  upstream port with a `kairos` shape, and on a route with `tls` the route's own: the front holds
  it, and the service listens on its upstream port, which the front reaches it at), and
  `stowage-front.yaml` publishes nothing for it. Its
  namespace is the host's, so it is given none of the network settings a container's own
  namespace takes. The rest of the stack still reaches it by name: every other service with a
  network of its own (the front included), and the provision hook's and a `command` provider's
  containers, map its name to the host's gateway (`extra_hosts: <service>:host-gateway`); the
  firewall accepts, from the stack's bridges (`iifname "br-*"`), the ports it is reached on
  inside: its routes' ports (a route with `tls`: its upstream port, never the route's), the front's routes' upstream ports to it, and the ports it exposes
  (its `expose:` and its image's `EXPOSE`) — from every container of the stack, so a front
  route's guard does not hold there (lint warns of a guarded route to it). It reaches the services it `depends_on` by name too:
  each one with a network namespace of its own is published on a loopback address of its own,
  `127.0.4.<n>` (n from 1 to 254, at most 254 such services; n follows from the service's name
  and the install's compose project, the next free one on a clash, so a service added or removed
  moves another only when their names clash, and two installs on one Docker host seldom share
  one), on the ports it
  exposes (its `expose:`: a port or a range of at most 64, over TCP unless `/udp`, another value
  failing the start and naming the service; then its image's `EXPOSE`, one it cannot take left
  out and logged, as is the whole `EXPOSE` of an image the engine cannot read at that start —
  the start's re-pull of a gone image writes them again) but those the host holds on every
  address — SSH's 22, the TLS front's ports, and the services on the host's network's own ports (their routes',
  the front's routes' upstream ports to them and the ports they expose) — each logged (`S's tcp/80 is not
  published for T: the host holds it on every address`); the service maps their names to those
  addresses (another L4 route's service to `127.0.0.1`). A dependency in another service's
  namespace or the host's is logged and not mapped (`S (…) depends on P, whose network is M: it
  cannot reach P by name`), and so is one left with no port, at each start (`S (on the host's
  network) depends on P, which exposes no port it can be published on: it cannot reach
  P by name (give P's ports in its expose:)`) — but not one without a network (`network_mode:
  none`), nor one with no port that mounts a volume or a host path the service mounts too (a
  Unix socket there): neither is reached by name. The front's loopback address (`--address`) is never
  one of `127.0.4.0/24` (`address A is in 127.0.4.0/24, the addresses the services on the host's network reach their
  dependencies at: choose another`), on every shape. Upgrades and re-runs count a route's port as the stack's own
  while its service runs on the host's network. The health probe and the disk-pressure call
  reach such a service at `127.0.0.1`. A service of a profile that is off gets none of this.
- Services on the host's network (`services.<name>.host_network: true`): on Docker and the VM the
  service runs as the VM runs an L4 route's, all of the above included (`network_mode: host` in
  `stowage-content.yaml`, its dependencies by name at their `127.0.4.<n>` addresses, the rest of
  the stack, the provision hook and a `command` provider reaching it by name at the host's
  gateway, the VM's firewall accepting its ports from the stack's bridges): a VPN daemon and the
  tun device it opens, a resolver bound to it, a proxy reading a connection's original
  destination (`SO_ORIGINAL_DST`, which on a bridge returns Docker's DNAT target), none of them a
  route. An L4 route to such a service is published by no one, on Docker too: the service listens
  on the route's port itself, on the addresses it binds (no `bind_input` with a `docker` shape),
  and a Docker host's firewall is its operator's (the end of the install logs the route `on the
  addresses <service> binds on the host's network, behind this host's own firewall`, or `not
  served: <service>'s profiles are off`). A route of such a service with an `allow_input` or
  `interfaces` is held, once the operator consents (`tune --apply`), in an nftables table of the
  install's on the host's input hook (see "A Docker host's gateway" under `tune`), and its line
  says so: not consented, `on the addresses <service> binds on the host's network, behind this
  host's own firewall alone: the input holds of <KEY>'s list and the interfaces <roles> are in
  force once `<short>-stow tune --apply` consents`; consented, not loaded since this release or
  these values (or the table gone) `… behind this host's own firewall alone: the input holds of …
  are not in force yet: a start as root applies them (consented; `status` says what the last one
  did)`; held, `on the addresses <service> binds on the host's network, from the IPv4 and IPv6
  sources <KEY> holds, on the interfaces <roles> alone (the install's nftables table in the input
  hook, applied by each start as root)` (each part when the route has it). A route to a service
  a compose `network_mode: host` puts on the host's network instead is held by nothing, its list
  and interfaces included: `on the addresses <service> binds on the host's network (its compose
  network_mode), behind this host's own firewall alone: nothing holds the route's list or
  interfaces there (services.<service>.host_network: true holds them once `<short>-stow tune
  --apply` consents)`. A Docker
  host's own listeners are its operator's too: a dependency's port one of them holds on every
  address cannot be published at `127.0.4.<n>`, and the start fails, naming it.
- File inputs (an input's `type`: `file` or `pem`): a certificate, a CA bundle or a key handed to
  a service as a file. On each command taking `--set` on Docker and the VM, but `provision`:
  `--set-file KEY=PATH` (repeatable; `--set` and `--set-file` of one input are refused, as is one
  that is no file input); in `--answers`, `KEY: {file: PATH}`; on a terminal the form asks its path
  (never masked, as a path is no secret, and checked as it is typed). The environment never gives
  one; `--secrets` gives a secret one. The content is at most 48000 bytes and an empty file is refused (`--set KEY=` leaves an optional input empty). A file for an input this release takes as text is refused as it is given, as is any value in the recorded form below (`KEY: is no file input of this release`); a fetched release's installer judges them, as `upgrade --version` passes `--set-file` on. A `pem` input
  takes PEM blocks with nothing after the last (text before or between them, a bundle's comments, is kept), every block must decode (`3 PEM blocks open, and 2 of them decode`): a `CERTIFICATE`, `PRIVATE KEY`, `RSA PRIVATE KEY` or
  `EC PRIVATE KEY` block must be well-formed DER, any other type is taken as it is, and an encrypted key (an `OPENSSH PRIVATE KEY`'s too) is
  refused (`CA: PEM block 2 (CERTIFICATE): does not parse`, `no PEM block`,
  `text after PEM block 1`, `an encrypted key: give it without its passphrase`). `.env` records the
  value as `stowage-file:<the content's base64>`, on its one line, so re-runs, upgrades, rollbacks,
  `secrets export` (a secret one), `--secrets` and the VM's settings carry it as any input; `--set
  KEY=stowage-file:<base64>`, an answer's plain string and the settings' `inputs` give that same form, and
  anything else but empty is refused (`not a file's content: give the file with --set-file
  KEY=PATH, or KEY: {file: PATH} in --answers`). A log, `--dry-run` and `vm create`'s summary show
  a non-secret one as `sha256:<12 hex>`, a secret one `<redacted>`. `vm create` puts a non-secret
  one in the seed, refused when it carries the cloud-config past what the cloud takes as user data (Amazon EC2: 16 KiB, Microsoft Azure: 64 KiB; `the cloud-config is N bytes, and … takes …: give smaller files for KEY; an optional one can be left out and given over SSH once the VM answers, with `install --set-file``); a secret one is refused there as any secret input, given over SSH with
  `--secrets`. An upgrade to a release that cannot read a recorded input, a text it declares as a file, a file it declares as text or a file a `pem` input refuses, in any mode, is refused before it writes anything (`KEY: <project> <version> declares it as a file, which cannot read the value recorded: the project must declare a changed input under a new key`); one that requires a file input recorded empty asks it as an input it adds; and a `rollback` to a release that cannot read a value given since takes back the one it ran with, or none (`KEY goes back to the value <project> <version> ran with`). Each start, and every write of `.env` before it (so a path `.env` names always exists: a compose command run before the stack's first start, `exec` or `run`, never has Docker make a directory there), writes each file input's file under `.stowage-inputs/` in the install
  directory (the directory 0700, each file 0644: a bind mount lets a container of any uid read the
  file, and the host's other users stay out), named `<KEY>-<12 hex of the value's digest>`, and
  records its path as `STOWAGE_INPUT_FILE_<KEY>` in `.env`, relative to the install directory, for
  every file input whatever its `when` or `shapes`; a value left empty writes an empty file, so a
  mount never makes a directory. With `advanced: true` it is never asked (`--set-file`, `--answers` or
  the VM's settings give it) and its file is empty until then; `status` shows it as a `tunable` by
  `sha256:<12 hex>`, a secret one `<redacted>`. A service mounts it: `- ${STOWAGE_INPUT_FILE_CA}:/etc/app/ca.pem:ro`.
  A new value is a new path, so compose recreates the services mounting it; the files of earlier
  values and of inputs no longer declared are removed once the stack has started (a warning when
  that fails). `uninstall` keeps them with `.env`, and `--data` removes them. Lint refuses `${KEY}`
  of a file input in the compose file, `STOWAGE_INPUT_FILE_<KEY>` of what is no file input, and a
  file input read as text: as a route's domain, allowlist, forward auth or basic auth, an L4 route's
  or a service's address or bind, a set, a table's input, an extension's,
  or in another input's `default`. Reading `STOWAGE_INPUT_FILE_<KEY>` counts as reading the input.
  A provision hook's `env`, a handoff step's (see [kits](kits.md)) and a `command` provider's (`health`, `database.schema_compat`) may name a file input: its container gets the file read-only at
  `/run/stowage/inputs/<KEY>` and `STOWAGE_INPUT_FILE_<KEY>` holding that path, never the recorded
  value (these are the hook's only mounts). The file is empty while the input is, so a hook tests
  its size; `provision` writes it first, as no start did. `provision --set` refuses a file input,
  whatever reads it (`--set: KEY is a file input`), naming the re-run that changes it:
  `--set-file KEY=PATH` or, for an optional one, `--set KEY=` (on the VM, `sudo <short>-stow install`). On Kubernetes the hook's Job gets the same: the file read-only at `/run/stowage/inputs/<KEY>`, from the Secret below, and the variable holding that path; a hook cannot return that variable. A `command`
  provider's container (Docker and the VM, where it runs) gets the file when its `env` lists the
  input, written first when no start wrote it, and nothing of the input when it does not.
  On Kubernetes a file input is asked as on Docker, with `--set-file` on `k8s install` and `k8s upgrade`, which replaces the recorded file (`--set-file` passes on with `upgrade --version`, and an installer made before it refuses it as unknown). The release's Secret records its value as above, and the Secret `<release>-stowage-files` (labelled, applied server-side beside it, one of that name another tool wrote never written over) holds its content under its key, an empty file while the input is empty, for the chart to mount from `.Values.stowage.files`. A release with no file input writes no such Secret, gives `files: ""` on every deploy and leaves one of that name another tool wrote alone. A key no input declares any more stays with what it holds until `k8s uninstall` deletes the Secret (in every case, as the release's Secret brings it back): the release a rollback or a failed upgrade leaves running mounts it. So the content of a dropped file input, a secret one's too, stays in that Secret until then; `kubectl delete secret` before the next deploy clears it. A release declaring that input again asks it, as any input it adds; left empty, its file is emptied, logged (`input KEY: nothing recorded, so its file in the Secret <release>-stowage-files is emptied`). An `upgrade`, or `install` over a kept Secret, is refused when a value it keeps is one the release cannot read (the message above; an install given the key replaces it). `--given` replaces a value of the right form this release's checks refuse, and on an upgrade never changes its form, text to file or back, as the release a rollback brings back reads it too. An upgrade asks a required file input recorded empty, and restarts what reads it. `k8s reset-db --new-baseline` takes `--set-file` for a file input the release adds; without `--new-baseline` it refuses the flag. A hook whose `env` names a file input no longer asked on Kubernetes gets neither its file nor its value.
- Secrets delivered as files (`as_file: true` on a `secrets[]` entry, or on an input with `secret:
  true`): the value is recorded as any other, but a service reads it from a file, never from a
  variable — a variable is in `docker inspect`, in every child process's environment and in
  whatever in the container parses untrusted input. On Docker and the VM each start writes it
  beside the file inputs, `.stowage-inputs/<KEY>-<12 hex>` (the same modes: the directory 0700,
  the file 0644), the hex an HMAC-SHA256 of the value keyed with the install's random
  `STOWAGE_FILE_SALT` (recorded in `.env` at the first start that writes one, never logged or
  shown), so the name `docker inspect` and the container's mounts show tells nothing of the value;
  and records its path as `STOWAGE_SECRET_FILE_<KEY>` in `.env`; a service mounts it (`- ${STOWAGE_SECRET_FILE_DB_KEY}:/run/secrets/db_key:ro`) and is
  told its path in a variable of its own (`DB_KEY_FILE: /run/secrets/db_key`, the `_FILE`
  convention many images read). An optional input left empty writes an empty file. A new value
  (`secrets set`, a re-run giving the input) is a new path, so compose recreates what mounts it,
  and the file of the old value goes once the stack has started; the path's change is not
  logged, and `--dry-run` shows the path and the salt `<redacted>`. Lint
  refuses `${KEY}` of such a secret anywhere in the compose file (`${KEY} is delivered as a file
  (as_file: true), never as a variable: mount ${STOWAGE_SECRET_FILE_KEY}`), `as_file` on an input
  that is no secret or is a file input already, on a secret that rotates (its passes hand the
  services `KEY_NEXT` and `KEY_PREVIOUS` as variables beside it). A provision hook's `env`, and a
  handoff step's (see [kits](kits.md)), and a `command` provider's, may name one: its container gets the file read-only at
  `/run/stowage/inputs/<KEY>` and `STOWAGE_SECRET_FILE_<KEY>` holding that path, never the
  variable, on every shape. `provision` (and a handoff's step) refuses an install whose `.env` no
  longer holds `STOWAGE_FILE_SALT`, naming the `install` re-run that records it, and on
  Kubernetes a listed key the release's Secrets do not hold, naming it and `k8s install`; a
  `command` provider's run is refused the same way without the salt. On Kubernetes the value is written to the Secret
  `<release>-stowage-secret-files` (labelled, applied server-side, one of that name another tool
  wrote never written over), never to `<release>-stowage` (one that Secret already holds, from a
  release that read it as a variable, stays there with its value, as that release reads it after
  a rollback or a failed upgrade, while a revision of the release's helm history reads it there: a
  run drops it once every deployed revision lists it in its values' `stowage.asFile`, the keys a
  release delivers as files), so an `envFrom` of the release's Secret cannot
  reach it; a key that Secret holds stays there too, given the current value, while a later
  release no longer delivers it as a file, so a rollback never mounts an older value, and one no
  release declares any more stays there alone until `k8s uninstall`; the chart mounts it from `.Values.stowage.secretFiles` as a Secret
  volume, as [examples/full](../examples/full/deploy/chart/templates/api.yaml) does. Every key the
  release delivers so is there, empty while it holds none. An upgrade reads it back from there,
  and `k8s upgrade --given` restarts what mounts it; `k8s uninstall` deletes it, and keeps it
  with `<release>-stowage` when the data is kept. `secrets show` reads it, and `status --json`
  lists a secret input recorded there.
- Optional services (an input's `profile`): the install records `COMPOSE_PROFILES` in `.env`, the
  profiles whose input holds a value, comma-separated and sorted (recorded empty while none is;
  not recorded for a project whose inputs name no profile). Every `docker compose` the installer
  runs starts exactly those, a shell's `COMPOSE_PROFILES` never overriding it; one an operator runs
  in the install directory reads them from `.env`, unless their shell exports `COMPOSE_PROFILES`
  (compose prefers the environment). A run that turns a profile off removes its services'
  containers before the stack comes up (`docker compose --profile <each> rm --stop --force
  <services>`: `up` would leave them running).
- TLS mode: each route on its domain over HTTPS, only the HTTP and HTTPS ports published (80
  and 443 on every address, HTTP/1.1 and HTTP/2; `--http-port` / `--https-port` move them: with
  `acme` the public ports stay 80 and 443, forwarded to them, unless an L4 route of the project
  holds TCP 443 (below); otherwise the moved HTTPS port is the public one, in the URLs and the redirect from plain HTTP; `--https-port 80` is refused, 80
  being the front's plain HTTP in its container). An upgrade writes each route's URL again from
  the release's routes: its domain input's recorded value, the recorded port and its path (in
  loopback mode the recorded address and port, with its path); it refuses a release whose route
  takes its domain from an input the install does not record, or records empty, and one whose
  routes clash on the recorded domains, naming the re-run that gives them (`<ctl> --dir <dir>`). `vm create` refuses these ports
  (an L4 route's, and 22, the VM's SSH, included) before its form, and the domains after it, as the VM's install would,
  before anything is written. The front listens on 80 and 443 in
  its container whatever the host ports (`stowage-front.yaml` publishes `${STOWAGE_HTTP_PORT}:80`
  and `${STOWAGE_HTTPS_PORT}:443`), and with a moved public HTTPS port it also serves each domain
  on that port (the site `<domain>, <domain>:<port>`), for the stack's services that dial a
  route's URL. The routes of one domain are one site: each route with a `path` serves its prefix
  (the path itself and what is under it; the longest first), the route without one every other
  path, and without such a route another path answers 404 (paths match whatever their case, so
  two differing by case alone are one path). Each route's URL is
  `https://<domain>[:<port>]<path>` (`STOWAGE_URL_<ROUTE>`). Two routes given one domain (two
  inputs of one value) are refused when they serve the same path, at an install, a re-run and an
  upgrade, and so is a route with `client_auth` given a domain another route has (rendered all
  the same, it answers 403 to everyone) (`<route> asks for a client certificate on
  <domain>, which <route> has too: a certificate is asked for a whole domain`). Given values are checked before the
  form opens. `--domains`, `--set` and `--answers` give a domain; an exported variable alone picks TLS only
  for a project that offers no loopback mode, and on a terminal it is asked, as the default, never
  recorded unseen. `--cert` picks `byo`; a `byo` install refuses a directory already holding a
  `tls/`, and a mismatched certificate and key re-open their form, saying why. A route's domain is its `domain_input`, an input like any other
  (`--domains route=host` is the shorthand, an L4 route with `tls` among the routes it names); giving one picks TLS: `acme`, or the project's
  first HTTPS mode when it does not offer `acme`, unless `--tls` says otherwise. Domains are lowercase DNS names, one per `domain_input` (asked once for the routes sharing it; `--domains` giving those routes two values is refused). Safe defaults stay safe. One
  certificate source per mode, never a fallback: `acme` (Let's Encrypt alone, or the CA `--acme-ca` names, below; HTTP-01 or
  TLS-ALPN, so ports 80 and 443 must reach the host — with moved ports, a run says to forward
  them, and that IPv6 forwards no port: a domain whose AAAA record names the host is reached on
  80 and 443 themselves; beside an L4 route on TCP 443, the front moved off it
  (`front.https_port`), HTTP-01 alone is used, so port 80 alone must reach the front for the
  certificates, and the routes' URLs name the moved port, which clients dial as it is (a run says so, and an
  upgrade whose release adds or drops such a route warns that the URLs' port changed: `the routes'
  URLs now name port N, not M` — on the VM in the host daemon's log alone, neither in the
  upgrade's output nor in its dry run's: read the release's changelog first);
  `STOWAGE_ACME_EMAIL`, optional, is checked
  as an address), `byo` (`--cert` / `--key`, PEM: checked as a pair, unexpired and covering every
  domain, and its chain — without `--ca`, it must verify to a CA this host trusts with the
  intermediates the file holds, so a leaf given without its intermediate is refused, naming its
  issuer; a chain ending at a self-signed certificate no host trusts, a private CA's, is said and
  kept — then copied into `<dir>/tls/` 0600 (readable by the installer's user alone; each start copies it into the front's volume, see the front above); `status` shows its end, and warns from 30 days
  before it; a CA with a P-256 key in its chain or `--ca` is warned about: **P-256 CAs** below), `internal` (Caddy's local CA; its root is
  `/data/caddy/pki/authorities/local/root.crt` in the front; `secrets export` carries it and its
  key, so a machine made again with `--secrets` keeps the root. An install entering this mode —
  a new install, or a re-run moving to it — without a root from `--secrets` gets a P-384 root
  the installer makes (ECDSA P-384, signed with SHA-384, valid 3652 days, named `<name> Local
  CA <year> <ID>`, where `<ID>` is the first 4 bytes of the SHA-256 of the root's DER public key
  in upper hex, the year in UTC: two roots share a name only when their 32-bit IDs collide),
  recorded as `.stowage-front-ca-new` (0600) and put in the
  front's volume before the front starts, only when the volume holds no root: one there is kept
  (`the front's local CA is the one its volume holds`), else `the front's local CA is a new P-384
  root`; a start that fails before keeps the record, and a run outside the internal mode, or of
  a release without a front, deletes it. A P-384 or P-521 root signs each leaf itself (Caddy's
  `sign_with_root`, turned on by `stowage-sign-with-root.caddy` beside the root, which the
  Caddyfile's `cert_issuer internal` imports; each start removes any other `stowage-*.caddy`
  there, and that file unless it holds `sign_with_root` alone), so the front serves the leaf and
  the root, and no intermediate; any other root, such as a P-256 one Caddy made, is kept and
  issues through Caddy's P-256 intermediate. A kept root keeps its name — a root made before
  0.57.0 has one shared with other installs (`<name> Local Authority - <year> ECC P-384 Root`, or
  Caddy's `Caddy Local Authority - <year> ECC Root` before 0.56.0), which a Windows client
  trusting another root of that name refuses; an install keeps it across upgrades and re-runs
  (renaming it would be a new root every client trusts again); a root of the new name comes only
  with a new install made without `--secrets`. The leaf is ECDSA P-256 either way, for the TLS 1.2
  clients that offer P-256 alone; under a P-384 root, a client verifying the chain checks a P-384
  signature with SHA-384, which OpenSSL does even when offering P-256 and SHA-256 signatures
  alone. The local CA's chain names no CRL or OCSP responder, so a client that refuses a chain it
  cannot check for revocation refuses this one: Windows' `curl.exe` (Schannel) fails with
  `CRYPT_E_NO_REVOCATION_CHECK` (0x80092012) even with the root trusted, unless given
  `--ssl-no-revoke`; browsers go on). `dns-cloudflare`
  (Let's Encrypt alone, or the CA `--acme-ca` names; DNS-01 through Cloudflare, so no port needs to reach the host for
  issuance; `STOWAGE_ACME_EMAIL` as with `acme`; `STOWAGE_CLOUDFLARE_API_TOKEN`, required and
  secret, a token with Zone DNS Edit on each domain's zone, in the form Cloudflare issues — 35 to
  50 letters, digits, `-` or `_`, or `cfut_` / `cfat_` and at least 32 more — recorded in `.env`
  and given to the front's container as `CLOUDFLARE_API_TOKEN`; the project's services and the
  provision hook are not given it, though a stack that reads `.env` itself — an `env_file` or a
  mount of the install directory — sees it like every recorded value). HSTS is sent except with `internal`: `Strict-Transport-Security: max-age=31536000; includeSubDomains`, or `max-age=31536000` alone when the spec's `front.hsts_subdomains` is `false`.
  **Key exchanges**: in every TLS mode, each site and each L4 route the front terminates TLS on
  offers `x25519mlkem768` (the X25519 + ML-KEM-768 post-quantum hybrid, chosen first by any
  client offering it), `x25519`, `secp256r1` and `secp384r1` (for a client held to CNSA's P-384).
  The certificate keeps Caddy's key type (ECDSA P-256), and TLS 1.2 and 1.3 and their cipher suites
  keep Caddy's defaults, so a client the front served before is still served. A TLS 1.2 client
  that accepts P-384 alone is not served: in TLS 1.2 its curves bound the certificate's too.
  A client sending no server name, or one the front has no site for, is answered with Caddy's
  defaults (without `secp384r1`).
  **Another ACME CA** (`acme` and `dns-cloudflare` alone): `--acme-ca URL` gives the ACME
  directory the front's certificates come from instead of Let's Encrypt's — a private CA's
  (step-ca, Pebble), another public one's — and `--acme-ca-root FILE` the root, PEM CA
  certificates alone, that directory's own TLS chains to, for a CA this host's system trust would
  not verify (given, it is the only root the front trusts that directory with). The URL is an
  `https://` URL with a host and no user, without a space, a quote, a brace, a backslash or a `#`
  (`--acme-ca <url>: is not an https URL …`); it is recorded as `STOWAGE_ACME_CA` in `.env` (a
  value Stowage keeps, which the compose file cannot read) and written into the Caddyfile's global
  options as `acme_ca <url>`, the root copied (its certificates alone) into
  `<dir>/stowage-front-acme-ca/root.pem` (0644, the directory 0755), mounted read-only into the
  front at `/etc/caddy/acme-ca/` and named `acme_ca_root /etc/caddy/acme-ca/root.pem`; both enter
  the front's configuration digest, so a change recreates it. Both are refused in another mode
  (`--acme-ca is for --tls acme or dns-cloudflare, not <mode>`), a root with neither `--acme-ca`
  given nor one recorded (`--acme-ca-root is the root of --acme-ca's directory, and this install
  uses Let's Encrypt's: give --acme-ca URL with it`), a root with `--acme-ca none`, and a root that
  is unreadable, holds no PEM certificate, text after its certificates, a key or a certificate
  that is no CA. A re-run keeps both, each change logged (`changing STOWAGE_ACME_CA: <was> →
  <url>`); a re-run's `--acme-ca-root FILE` replaces the root; `--acme-ca-root none` removes it;
  a new `--acme-ca` given without `--acme-ca-root` removes the root, which belongs to the CA it was
  given with; `--acme-ca none` goes back to Let's Encrypt, its root removed; a move to `byo` or
  `internal` removes both. `status --json --values` shows the URL (`acme_ca`). On the VM the
  install's re-run takes them as on Docker (`sudo <short>-stow install --acme-ca URL
  --acme-ca-root FILE`); `vm create` does not.
  **P-256 CAs.** Windows distrusts a root with a P-256 key from 2027-02-23, and Chrome, Edge and
  WebView2 refuse a TLS server chain holding a P-256 CA key from 2027-03-15 (a locally installed
  root included; a leaf's own curve is not concerned). The install warns, and serves on, when it is
  given one, at a first install or a re-run: a CA of the chain a client builds for a byo
  certificate — its intermediates and the root it ends at, to the CA `--ca` gives or the install
  keeps, else to the host's trusted CAs; a chain whose CAs are all on another curve when there is
  one; a self-signed certificate itself, which its clients trust as a root; what the files hold
  when it verifies to none — (`warning: the TLS chain holds "<CA>", a CA with a P-256 key: …; get a
  certificate from a P-384 CA, and give it with --cert and --key (and --ca for a private CA)`), or
  a `--client-ca` (`warning:
  --client-ca: the client CA holds "<CA>", a CA with a P-256 key: no browser date applies to client
  certificates, but Windows distrusts such roots from 2027-02-23; give --client-ca a P-384 CA once
  it issues the clients' certificates`). `--acme-ca-root` is not checked: only the front's ACME
  client trusts it. `status` (a `warning:` line each) and `status --json` (`ca_warnings`) say the
  same of the byo chain the install holds, and of the chain the front serves in the `acme`, `dns-cloudflare` and `internal` modes:
  read by a TLS handshake on this host's `127.0.0.1` at the HTTPS port, for each domain of a route
  without `client_auth` (one with it would refuse a handshake without a client certificate), all
  within 2 seconds, not while the front waits for a restore. An ACME CA's P-256 intermediate
  (Google Trust Services' WE1) is so named once the front holds its certificate (`…; move to an
  ACME directory whose chain is P-384: a re-run with --acme-ca URL (or, from another directory,
  --acme-ca none for Let's Encrypt's, whose ECDSA chain is P-384)`); before that, the front may log each handshake for a
  domain it holds no certificate for; a front that does not answer adds nothing. In the `internal`
  mode a P-256 CA in that chain is the intermediate of a local root Caddy made before Stowage 0.56,
  which the mode, a demo's, never replaces (`…; this front's local CA was made before Stowage 0.56,
  and --tls internal, a demo's mode, never replaces it: a new install makes a P-384 one, unless
  --secrets gives it this install's export, which carries the old root`).
  **Which verifier checks a chain.** A registry's TLS chain is checked with Go's verifier against
  the CAs the machine it runs on trusts, plus the CA it is given: Stowage's (a mirror's
  `--registry-ca` added to the machine's CAs) and the OpenTofu provider's (its `registry_ca`, added
  alike). The chain a client builds for a byo certificate (above) ends at the CA `--ca` gives or
  the install keeps, alone, and at the machine's trusted CAs only when there is none. On
  Linux, the host of every install (Docker, the VM, a cluster's installer), Go reads the system's CA
  bundle (or `SSL_CERT_FILE` and `SSL_CERT_DIR`) and applies no distrust date of its own: a root
  that Windows or Chrome distrusts stays trusted until the distribution's bundle drops it, so the
  P-256 warnings above are Stowage's own, whatever the host trusts. On macOS (the operator's
  `<short>-stow vm …` and `<short>-stow k8s …`, the provider) and Windows (the provider), the
  platform's verifier checks a chain first, so it inherits the platform's distrust (on Windows, a P-256 root
  from 2027-02-23). When that check fails and a CA was given, Go's verifier checks the chain
  against that CA alone, with no distrust date. Setting `SSL_CERT_FILE` or `SSL_CERT_DIR` there
  turns the platform's verifier off; Go's own then reads those files.

**Backups, restore and the disk-pressure watch on Docker.** The VM's host daemon's code runs in
the Docker installer's process for one command (no daemon stays): run by the installer the install
keeps (`<dir>/<short>-stow`, the release it runs; another is refused).

- The dumps an upgrade takes (on the VM too, in the install's directory there): `snapshots/`
  (0700) holds each as `<UTC time>.sql.gz` (0600), a gzip of `pg_dump`'s SQL, or
  `<UTC time>.sql.gz.age` when the install's backup settings have recipients (`backup config
  --recipient`): encrypted to them as it is written, never plain on the disk. Without recipients
  the upgrade goes on with a plain dump and warns (`warning: the dump of the database is not
  encrypted: …`, naming the `backup config` that sets them, or that the release declares no
  backup). Recipients that do not read (a `backup.yaml` that does not parse, a key that is none)
  refuse the upgrade before anything changes, its dry run too, and on the VM before the release's
  OS is written: `the upgrade encrypts its dump of the database to the backup recipients, which do
  not read, so nothing was changed: …`; the fix names the file to correct, and what removing it
  instead loses (the backups' destination, its credentials and the schedule; the dump is then
  plain). A `backup.yaml` the user of the upgrade may not read (written through `sudo`, 0600) is
  refused as such, with the `sudo chown <uid> <dir>/backup.yaml` that gives it to that user: root's
  timers still read it, while an upgrade through `sudo` would leave the install's own files, its
  `.env` first, root's alone. A later `sudo … backup config` makes it root's again.
  The newest 3 are kept, plain and encrypted ones together, and the one the kept previous
  release's state names besides, whatever its date: an upgrade removes the others once its own
  dump is whole and named by that state (`removed the older dump …`), with what a dump cut off
  left (`….partial`, and an earlier Stowage's `.partial-<digits>`), and no file of another name. One it cannot remove is a warning. It logs its
  dump's size (`dumped the database: <file>, <size>`) and what all of them take (`<dir> holds N
  dump(s), <size> in all (the newest 3 are kept)`).
  `restore --input FILE` loads one, on Docker and the VM, told from a backup's archive by its
  content, whatever its name; an encrypted one with `--identity FILE`, a plain one without. It
  loads as a backup's dump does (a database of its own, swapped in once it loaded whole, the
  services but the database stopped meanwhile), then the stack starts, its migrations running on
  the data of an earlier release as after an upgrade, and the hook runs. It holds the database
  alone: the volumes stay as they are, as the confirmation and the log say. It needs a database,
  not a backup the release declares. The digest the upgrade recorded (`.stowage-dumps.json`)
  proves it; a dump recorded from a later release than the installed one, or from another schema
  baseline, is refused. A file under a recorded dump's name with another content is refused, `--unrecorded` or not
  (`<name> differs from the record of the dump this install took under that name …`): it was
  altered or damaged. The name is all that tells it: one altered and renamed, or given on standard
  input, cannot be told from one never recorded. One without a record (an earlier Stowage's, another install's) is refused
  without `--unrecorded`: nothing then says what release it is of, and its statements run with the
  database's migrate role's rights, `psql`'s own commands in it as the database container's user.
  Before anything stops, the file is read whole: one cut short, that the identity does not
  decrypt, or that is no `pg_dump` restores nothing. While a restore left the volumes half
  restored, a dump is refused: that restore is finished first. So is one into an install made again
  by `--secrets` that still awaits its data, when the release's backup holds more than the
  database: its volumes, or the front's certificates in an ACME TLS mode (`<project> was made
  again by --secrets and still awaits its volumes …, which a dump does not hold: nothing
  restored`): the backup is restored first (`backup config`, then `restore OBJECT`), then the dump
  loads. With no backup to restore — the dump is the only copy —, `provision` ends the wait
  without one, then the dump loads: the volumes start empty, the front asks its CA for new
  certificates, and the hook runs on the empty database, then again on the dump's data. Where the database is all there is to restore, the dump ends the wait as a restore does.
  A rollback refused for the schema prints the command that loads its dump, with the flags that
  dump needs; at the boot of a VM that went back to its previous OS, where no restore runs, it
  names first the `upgrade --version V` that writes the installed release's OS again and reboots
  into it. It gives the data back to the release installed, which migrates it again, and what
  was written since the upgrade is lost; going back to the earlier release itself takes a fresh
  install of it.
- `backup config|run|status|list|verify|export|remove`, `restore OBJECT` and `restore --input` (`--dir
  D`, the other flags as on the VM — see "Backups" and "Backups kept on the host, and pulled over
  SSH" under the installer on the Kairos VM: `--keep-local N`, `backup run --output FILE|-`,
  `backup export`, `restore --input FILE|-`, the archive they stream; `backup remove OBJECT
  [--yes] [--last] [--dry-run] [--json] [--accessible]` under "Backups") take a project's `pg-age-rclone`
  or `volumes-age-rclone` backup: the settings in `backup.yaml` (root's alone), the last run in `backup-last.json` and
  the uploaded objects' digests a restore checks in `backup-digests.json` in the install directory, each backup's seal beside it ("A backup's seal" there: the key is the install's `STOWAGE_BACKUP_KEY`), the volumes' archives (and, in the `acme` and `dns-cloudflare` TLS modes, the front's ACME account and certificates: "The front's certificates" there) and the dump encrypted to the recipients as they
  stream to the backup runner
  (`<name>-backup`, pulled with the stack's images, by digest, since a release of a project with
  the `docker` shape and a `pg-age-rclone` or `volumes-age-rclone` backup publishes one, and pulled again when the engine
  lost it), and the restore into a database
  of its own, swapped in only once it loaded, then the stack up and provisioned. The backups
  kept on the host are in the install directory's `backups/` (`.output/` there for the one
  `backup run --output` streams out; `.stowage-restore-input/` beside them for an archive
  `restore --input` was given, removed as that restore ends and as the next one starts):
  `uninstall` keeps them with the directory, and `--data` deletes them with it. The schedule is
  a systemd timer of the install's own, `<name>-backup-<8 hex of the install directory's
  digest>.timer` and its `.service` (`ExecStart="<dir>/<short>-stow" backup run --if-configured
  --dir "<dir>"`: each path quoted, its `%` and `$` doubled and a control character escaped, as in
  every unit Stowage writes on a Docker host; in `Description=` the directory's `%` doubled, a
  control character `?`; a failed run tried again as on the VM: `Restart=on-failure`,
  `RestartSec=15min`, `StartLimitIntervalSec=3h`, `StartLimitBurst=6`) in `/etc/systemd/system`, written, enabled and started by `backup config` (and
  `--remove` removes them); on a host without systemd, or a run not as root, there is none (a
  backup runs when `backup run` is), and the schedule is kept unchecked. One process at a time
  runs the jobs (`backup run`, `verify`, `restore`, `restore --input`): it holds `.stowage-host.lock` in the install
  directory, and another waits for it, saying so; the reads and the settings (`backup status`,
  `list`, `config`, a settings change holding `.stowage-settings.lock` alone) never wait for a job, and `backup status` says `running` while another process runs a
  job (a backup, a verify or a restore). A signal stops the job the command runs.
- The disk-pressure watch (`hooks.maintenance.disk_pressure`): the install (each run of the
  installer that brings the stack up) writes, enables and starts `<name>-disk-<8 hex>.timer` and
  its service, which runs `<dir>/<short>-stow disk-check --dir <dir>` two minutes after boot and
  every 10 minutes: it reads the filesystem of the Docker engine's data directory (`docker info`'s
  `DockerRootDir`), and from `soft_pct` POSTs the level as the VM's watch does, the last POST kept
  in `disk-pressure.json`, which `status` shows. Without systemd or root it is not installed, and
  the install says so; a release without the hook removes the units.
