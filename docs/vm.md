# The installer on the Kairos VM (`<short>-stow` in the OS bundle)

[README](../README.md) · [Documentation index](../README.md#documentation)

The OS bundle carries `/usr/sbin/<short>-stow`: the installer with the release as the bundle carries
it — the manifest without its publication (no channel, tag, number, date or artifact beyond the
images), the compose file, the runtime spec, the trusted keys and the pull account — so one
bundle serves every channel it is promoted to. On the VM it runs as root or for the `admin`
group, installs into `/usr/local/<name>` (the persistent partition, which an A/B upgrade keeps)
and never pulls: it runs the images the bundle preloads, by their digest tag
(`<prefix>/<name>-<key>:sha256-<hex>`), each checked against the IDs the release records.

```bash
sudo <short>-stow install [--channel C] [--set KEY=VALUE]… [--set-file KEY=PATH]… [--answers FILE] [--no-input] [--accessible]
          [--ports route=port,…] [--address 127.x.x.x] [--tls MODE] [--domains route=host,…]
          [--cert F --key F [--ca F]] [--http-port N] [--https-port N] [--no-provision] [--dry-run]
          [--tune-profile default|network|release]   # on an installed VM, a higher profile applies at once, a lower one at the next reboot
          [--secrets FILE|- | --new-secrets]   (both: refused)
          [--given FILE|- | --kit FILE|- [--kit-code-file FILE]]   (with --secrets: refused)
          [--json]   # the run's result as one object, for a program (see "Exit status and --json on the VM")
<short>-stow --version               # (-v) the release this OS carries and the Stowage that built it, as the Docker installer's
<short>-stow describe [--json]        # what the release this OS carries offers, read with no install: the Docker installer's describe
<short>-stow status [--json [--values]]   # --values: the recorded values (machine-interface.md), the operator's alone; this OS's release, the install's (and `not finished` while a first install's stack comes up or its provision hook runs, or after one failed — with why, and the `sudo <short>-stow install` that runs it again; `"installing": true` and `"install_failed": "<why>"` in JSON; `awaiting its data: made again by --secrets: …` while an install given `--secrets` awaits its data, with the way on (`backup config` with the old install's destination, then `restore OBJECT --unrecorded`; on a release without backups, the data loaded by hand, then `provision`), `"restore_awaited": true`; with it, in the `acme` or `dns-cloudflare` mode, `the front waits for the restore, which brings its certificates back …`, `"front_waits": true`; `"made_again": true` for an install made by `--secrets`; `not running` while a restore left the volumes half restored, `"volumes_split": true`), the channel, the stack's tuning profile and whose it is (`tune       network (operator)`, `"tune"` in JSON), the system Kairos booted (active, passive — the fallback —, recovery, also while it resets the disk, or live), the last failed boot (until a later boot is judged healthy), the disk, a byo install's certificate (`cert`: its names, end and days left, with a warning from 30 days before it; `"cert"` in JSON), a warning for each CA with a P-256 key the install holds or its front serves (`ca         warning: the TLS chain holds "<CA>", a CA with a P-256 key: …`; `"ca_warnings"` in JSON, the chain the front serves read again at most every 10 minutes; [installer](installer.md), "P-256 CAs"), a network warning (`network    warning: …`, `"network_warning"` in JSON: IPv6 on and no IPv6 default route for a minute or more, but on a link whose static `address6` has no `gateway6`), on a release with `host.uplinks` the uplink in use and the mode (`uplink     lte (metered: upgrades, and backups to a destination, wait); mode auto`, `"uplinks"` in JSON, as `uplinks --json` gives it), the services
<short>-stow health [--json]          # ready, or fails saying why: the health gate's check, once
<short>-stow events [--after N] [--follow|-f] [--json]   # the event journal: jobs, reboots, boots and the health gate's verdicts, the first install; --follow waits for more until interrupted, through daemon restarts
<short>-stow ps [--json]              # the stack's services, state and health, then `down: <service> <why>` for each service down (as on Docker's `status`; the VM's `status` ends with the same); `--json`: each with `exit_code`, and when set (each absent when false, 0 or empty) `id`, `oom_killed`, `mem_limit_bytes` and `restarts` (these three from docker inspect)
<short>-stow logs SERVICE [--tail N]  # 1 to 5000 lines, default 200
<short>-stow exec [--stdin] SERVICE -- COMMAND [ARG…]   # in the running container, no terminal; --stdin (-i) passes this command's input (at most 4 MiB), else none; its outputs once it ends, its exit status
<short>-stow restart|stop|start SERVICE
<short>-stow provision [--set KEY=VALUE]…   # the provision hook again; --set as on Docker (an input only it reads, or a value it returned or declares it returns; empty forgets it); on a release without a hook, only the end of an install made again's wait for its data (no --set)
<short>-stow updates [--channel C] [--version V] [--json]
<short>-stow upgrade [--channel C] [--version V] [--set KEY=VALUE] [--set-file KEY=PATH] [--answers FILE] [--yes] [--no-reboot] [--skip-backup] [--metered] [--dry-run] [--unordered] [--accessible] [--json]   # ends at the reboot it schedules: status and events after it tell how it went
<short>-stow rollback [--yes] [--dry-run] [--accessible] [--json]   # reboot into the passive system: back to the release the last upgrade replaced; ends at that reboot
<short>-stow reset-db [--yes] [--no-provision] [--accessible]   # wipe the data, start again as first installed
          [--new-baseline [--channel C] [--version V [--unordered]] [--set KEY=VALUE] [--set-file KEY=PATH] [--answers FILE]]   # instead: a later release at another schema baseline, its OS written and booted, that boot wiping the data and given the inputs that release adds
<short>-stow restore OBJECT [--identity FILE|-] [--yes] [--accessible] [--unrecorded]   # load a backup into the database and its volumes (the volumes alone without one)
<short>-stow restore --input FILE|- --identity FILE [--yes] [--unrecorded]   # the same, of an archive `backup export` or `backup run --output` streamed out (- : standard input, then --yes)
<short>-stow restore --input FILE [--identity FILE] [--yes] [--unrecorded]   # the database alone, from a dump an upgrade took (snapshots/)
<short>-stow secrets export --recipient age1…… [-o FILE|-]   # the install's secrets, encrypted
<short>-stow secrets rotate KEY [--stage | --finish]   # a secret with rotation: true
<short>-stow secrets rotate KEY [--yes] [--no-input] [--accessible]   # a secret with replace: true, in one pass, confirmed first
<short>-stow secrets set KEY [--accessible] < value   # a secret with settable: true
<short>-stow secrets show KEY   # a settable secret's value, on a terminal only (the operator's socket)
<short>-stow host-key [--json]   # as root: this VM's own SSH host keys (P-384 first), the seed's one-time key retired
<short>-stow network [--json]          # the address, gateway and DNS servers, what sets them, a change awaiting confirmation
<short>-stow tune [--check]           # how the VM's network settings differ from what its boot tuning wants (the stack's profile); --check exits non-zero
<short>-stow network set --mode dhcp|static [--address A/P] [--gateway G] [--ipv6 [--address6 A/P] [--gateway6 G]] [--dns D,…] [--revert-secs N | --no-revert]
<short>-stow network confirm|revert   # keep the change awaiting confirmation, or undo it now
<short>-stow network reset [--revert-secs N | --no-revert]   # drop the override: back to the cloud-config's network
<short>-stow network set --role ROLE --mode dhcp|static|none [--address A/P] [--revert-secs N | --no-revert]   # a secondary NIC's override
<short>-stow network reset --role ROLE [--revert-secs N | --no-revert]   # drop it
<short>-stow ssh-allow [--json]        # the sources SSH accepts, what set them, a change awaiting confirmation
<short>-stow ssh-allow set CIDR[,CIDR…]… [--revert-secs N] [--json]   # replace them; the seed's are the first boot's alone from then on
<short>-stow ssh-allow confirm|revert [--json]   # keep the change awaiting confirmation (over a new SSH connection: `ssh -S none`), or undo it now
<short>-stow network set --role ROLE --mode static [--address A/P] [--dhcp-pool FIRST-LAST] [--dhcp-reserve MAC=ADDRESS]… [--revert-secs N | --no-revert]   # a LAN's (a bridge role); --dhcp-reserve none drops every address kept
<short>-stow lan [--json]              # on a release with a bridge: its address, its ports, its DHCP pool, its clients
<short>-stow uplinks [--json]          # on a release with host.uplinks: each way out, its state, the one in use, and the mode
<short>-stow uplinks auto | prefer ROLE | force ROLE [--json]   # the order declared; ROLE first while it works; ROLE alone, working or not
sudo <short>-stow network attach --role ROLE --mac MAC [--mode dhcp|static|none] [--address A/P]   # a NIC the release names, from the next boot
<short>-stow backup config [--json] [--destination REMOTE:PATH] [--rclone-config FILE|-] [--recipient age1…]…
          [--retention-days N] [--schedule CALENDAR] [--profile P] [--remove]   # show, change or drop the backup settings
          [--keep-local N]   # instead of a destination: keep the profile's N latest backups on the host
          [--lock | --unlock]   # the app socket may change none of the settings, or (unlocked) the schedule and the profile
          [--open | --close]    # unlocked: the app socket may also change the destination, recipients and retention, or (the default) not
<short>-stow backup run [--profile P] [--if-configured] [--metered]   # back up now, and wait for it
<short>-stow backup run --output FILE|- [--recipient age1…]… [--profile P] [--json]   # back up now and stream it out as one archive, no settings needed
<short>-stow backup export OBJECT -o FILE|- [--json]   # stream a backup kept on the host out as one archive
<short>-stow backup status|list [--json]   # the settings, the next and the last backup; the destination's backups and those kept on the host
<short>-stow backup remove OBJECT [--yes] [--last] [--dry-run] [--json] [--accessible]   # delete one backup, from the host or the destination, with its archives, its seal and its recorded digests
<short>-stow backup verify [--destination REMOTE:PATH] [--rclone-config FILE|-] [--recipient age1…]…   # write a probe file, as a job it waits for; the flags try settings unsaved
<short>-stow reboot|shutdown [--drain-secs N]   # 0 to 600, default 30
```

- The VM audits nothing itself, and holds no scanner: an operator audits its release, or
  exports its SBOMs, from their own machine (`<short>-stow audit --version V`, see the Docker
  shape; `audit --os --version V` for the VM's OS, the OS bundle and its disks, which `audit`
  leaves out), by the version `status` names.
- `install` is the Docker shape's first install (the same flags, form, checks and refusals) from
  the preloaded images, asking the inputs of the `kairos` shape (`inputs[].shapes`); its re-run
  is the Docker shape's too, moving between TLS modes and taking a new certificate (`--tls`,
  `--cert`, `--key`, `--ca` for a project with `front.publish_ca`, `--client-ca` for one
  with a `client_auth` route, and `--acme-ca` / `--acme-ca-root` for one offering `acme` or
  `dns-cloudflare`: another ACME CA than Let's Encrypt, see the Docker shape's TLS modes), and `--secrets` makes a
  first install with exported secrets (see `secrets export` under the Docker shape). `--kit FILE|-` and `--kit-code-file FILE` take a handoff kit, as on the Docker shape, and go as `--given` does; on either flag an input declared for other shapes alone is left out and logged (`… not an input of the kairos shape`). `--given FILE|-`
  takes what `vm create` gives over SSH, at most 1 MiB, strict YAML (`project`, `inputs` of KEY: value with a file input as `stowage-file:<base64>`, `tls` of `cert`, `key`, `ca`, `client_ca` as PEM; a certificate picks `byo`): a first install or a re-run, refused with `--secrets`, on Kairos's recovery system, when encrypted, for another project, holding nothing, with a `cert` or `key` alone, or a `ca` without a `cert`. Flags and `--answers` win: `--cert`, `--key` or `--tls` with another mode leave out the file's `cert`, `key` and `ca`, `--ca` and `--client-ca` their own, and the run logs what it left out. A first
  install takes the settings file `/etc/<name>/install.yaml` (written by the cloud-config `vm
  create` makes; YAML: `channel`, `tls`, `http_port`, `https_port`, `inputs` of KEY: value,
  `await_secrets` (the first install waits for what `vm create` gives over SSH), `ipv6` (the stack's network's: `vm create --ipv6` or `--stack-ipv6`), `release` (see `vm create`: the release whose OS a first boot takes first), and `registry` and `registry_ca` — a mirror and the file of its CA, taken as `--registry` and
  `--registry-ca`, so the install records them and its updates and upgrades read the mirror,
  with the login `registry-login` recorded for the mirror's host (below), else root's Docker login on the VM, anonymously when it has none —; any other key refused) for what its flags and `--answers` do not give (its `tls` is not taken when
  `--cert` or `--key` is given, nor when its `tls` is `none` and a domain is given, by
  `--domains`, `--set` or `--answers`; with `--tls none`, its domains are not taken); `tls: byo` (but beside
  `await_secrets: true` with no `install.yaml.given`, a seed's `--tls byo --await-secrets`, whose
  secrets export brings the certificate) and a secret input in it are refused (they are given over SSH). `--channel` (a channel name, as `lint` takes them) is recorded as
  `STOWAGE_CHANNEL`, the channel `updates` and `upgrade` follow, at the first install only,
  once the registry (the settings', else the project's) holds a release of the project on it, as
  `vm seed --channel` checks (`--channel C: the registry P holds no release of <name> on C`;
  a registry that does not answer refuses it too) (a
  re-run given it is refused, as with the other first-install flags; `--channel` on `updates` and
  `upgrade` names another for one run). A second run is a re-run, as on Docker: over SSH,
  `sudo <short>-stow install --set KEY=VALUE` (or `--answers`, `--domains`, `--ports`, `--http-port`,
  `--https-port`) changes what the install recorded and brings the stack up again; the settings
  file is read by the first install only, and every boot keeps what the install records.
- At every boot `<name>.service` runs `<short>-stow boot` (after Docker, `<name>-preload.service`
  and the cloud-config's boot and network stages, `cos-setup-boot.service` and
  `cos-setup-network.service`). With no install, it makes the first one from the settings file,
  with nothing asked; without that file, while a secret input the install requires has no
  value, or when the file says `await_secrets: true` (`vm create --secrets`, or material given over SSH), it does nothing,
  saying that `sudo <short>-stow install` (`--secrets`; `--given` when `install.yaml.given` marks that wait) makes it — and an install without
  it is then refused (`--given` does not meet the wait for `--secrets`, nor `--secrets` the wait for `--given`), as it would generate secrets the backups do not match, unless
  `--new-secrets` (the file lost) goes on, generating them, or with the flags that give the material again; a mark of `byo` keeps the mode `byo` unless `--tls` says otherwise, so that run asks for the certificate rather than moving to another mode (that run takes the
  settings file and asks the rest). An upgrade or a rollback a reboot stopped is finished first by
  the install's own `<short>-stow` (`.stowage-prev/` recording the release the install runs gives
  it away). Then an install of the OS's release comes up again (also when the removal of a crossing's mark fails, which the boot then fails with); an install of
  the release the last upgrade replaced (Kairos booted the passive slot) goes back to it with the
  install's own `<short>-stow` — the newer release's — which first brings the database up, so the
  check reads the schema the newer release left, and refuses as `rollback` refuses (a rollback
  barrier, a release that does not read the newer schema) or when the database does not come up; an install that went back from the
  OS's release stays as it is, brought up again (no upgrade loop: upgrade to a later release, or
  remove `.stowage-failed/` to try that one again); any other install is upgraded to the
  OS's release as `upgrade` does (its own `<short>-stow` brings its stack up first, then the database
  is dumped to `snapshots/` ("The dumps an upgrade takes", [installer](installer.md)), the replaced release is kept in `.stowage-prev/`, and the install
  keeps the OS's `<short>-stow`). The install's own `<short>-stow` is run only when it carries the
  release the install runs; otherwise the boot fails, naming it. It waits up to 30 minutes.
  `boot` and `boot-rollback` (the install's own `<short>-stow` going back, or finishing a stopped
  run without bringing the database up) are the boot's verbs, hidden from the help, and so is
  `health-gate`. Hidden flags:
  `--dir` (default `/usr/local/<name>`) on `install`, `boot`, `boot-rollback`, `health-gate`, `hostd`, `registry-login` and `vm seed`;
  `--settings` (default `/etc/<name>/install.yaml`) on `install`, `boot` and `registry-login`;
  `--socket` (default `/run/<name>/host.sock`) on every verb — the socket a verb asks, and the one
  `hostd` serves on.
- `status --json` is the host daemon's status (`GET status`, below), the core of the machine
  interface every shape's `status --json` shares: `format` (`1`, as the Docker installer's),
  `name`, `os` (the release this OS carries), `installed` (`{"version", "revision"}`, `null`
  before the first install), `previous` — the release the last upgrade replaced, which
  `rollback` goes back to (`{"version", "revision"}`; no `installer`, as the OS, not an
  installer, carries a VM's release), `null` when the install keeps none (before an upgrade, and
  after a rollback) — and `inputs`, the keys of the inputs the install records, sorted, never a
  value, so the output can be logged, whichever release declared them (the install's
  `STOWAGE_INPUTS`, as on Docker; absent before the first install, and when the install records
  no such list and the OS's `<short>-stow` carries another release than the one installed, a
  crossing whose boot fell back, and the install keeps no installer of it this one reads); then `channel`, `installing`,
  `install_failed`, what the first install recorded as Docker's `status --json` gives it —
  `registry`, `short_name`, `address`, `registry_ca` (`sha256:` of the registry CA the install
  keeps; left out when it keeps none, or when it cannot be read: the status always answers, and
  a poll logs nothing) — and the VM's own fields.
- `vm seed --json --disk-only --platform P [--registry R]` (as root) prints the disk set a VM of this
  release boots on P as the registry holds it, `{format, platform, disk: {<platform>: {format, image,
  os_gib, image_gib}}}`: whether this VM can be made again, which a program asks before it destroys it.
  It is the operator's [`vm seed --disk-only`](vm-create.md) without `app_gib`, `disk_gib` and
  `cloud_image`, which the VM's OS does not carry. It reads the release the OS carries in the install's
  registry (or R, a mirror), on whatever channel it was published and yanked or not; a registry without
  the release, or without a disk P boots, is refused (exit 3). A whole seed is the operator's
  installer's to write;
- `registry-login FILE|-` (as root) records the VM's own login to the registry it reads — the
  release's own or its mirror — a Docker config holding one `auths` entry for that host, `{"auths": {"HOST": {"auth":
  "BASE64(USER:PASSWORD)"}}}` (or `username` and `password` for `auth`), from FILE or standard
  input, at most 32 KiB. The operator mints one per VM in the registry: revoking it leaves every
  other install pulling. It is refused when not run as root, for another host than the release's
  own registry's or the mirror's (the install's recorded `registry`, before the first install the
  settings file's; the refusal names both), and for a file that is not one such entry (two entries, a credential store's `credsStore` or
  `credHelpers`, an `identitytoken`, no user or password; the error names the field, never a
  value). It is recorded in `/usr/local/<name>.registry-login.json`, root's alone (0600), beside
  the install directory: kept by the first install, upgrades, rollbacks and reboots, replaced by
  the next `registry-login`, removed by `registry-login --remove` (the release's own registry is
  then read with the pull account baked into the installer again, a mirror without a login). The
  VM's reads of that host alone take it — its updates, an upgrade's OS bundle (`kairos-agent`
  runs with a Docker config of it alone), a first boot's switch to another release's OS: on the
  release's own registry after the pull account's password its variable gives and before the
  account baked into the installer, on a mirror alone (the release's pull account is never sent
  to a mirror, nor the login to another host). `secrets export` does not carry it: it is the
  operator's credential for this VM, given again to a VM made again. `status` says `login      held for HOST`, `status --json`
  `registry_login` (the host), never the login. A recorded file that no longer reads fails the
  reads of its host, naming the file and the fix, and `status --json` says so
  (`registry_login_error`). `vm create --registry-login-file` gives it
  over SSH once the VM answers (see [vm-create](vm-create.md)); a program that made the VM from
  `vm seed` runs `sudo <short>-stow registry-login -` over SSH itself. The cloud-config never
  carries it.
- `describe [--json]` prints what the release this OS carries offers, with no install: the
  Docker installer's `describe` (see "The installer (Docker shape)" ([installer](installer.md))), the same object.
- **Exit status and `--json` on the VM.** `install`, `upgrade` and `rollback` take `--json`, as
  the Docker installer's verbs do (see "`--json` on the verbs that change an install" ([machine-interface](machine-interface.md))): one
  object on standard output at the run's end, `{"format", "result", "release", "refused":
  {"reason", "fix"}}` (`fix` absent when no advice holds on the VM), everything the run prints for people (`upgrade`'s release and changelog,
  `rollback`'s plan, the job's log) going to standard error, and a failure printing no object,
  only its error. `release` is the release the install runs as the run ends: `upgrade` and
  `rollback` end as their job schedules the reboot, so theirs is the release installed before
  that reboot, read from the daemon's `status` (absent when none is installed, or when the
  daemon does not answer then, said on standard error); after the reboot, a new `boot_id`,
  `boot_settled` and `boot_judged` and `installed` in `status --json` tell how it went (see
  `GET status` below). `upgrade` with nothing to upgrade to is
  `nothing`. `refused.fix` is advice for a person — what to choose or change —, never a command
  line to run, and holds on the VM: a refusal whose Docker fix names `--dir`, the installer the
  install keeps run by hand, or a flag of the upgrade (which on the VM takes none) carries no
  fix here, and is still a refusal. Each `<short>-stow` run exits `0` done or nothing to do, `3`
  refused (a rule said no before anything changed, the error on standard error naming what is
  wrong), `1` failed.
  The refusals: on `install` (a first install or its re-run, which the VM runs itself as the
  Docker shape does): `--secrets` with `--given` or `--kit`; a directory holding another
  project's `compose.yaml`, or that became an install meanwhile; a re-run given `--secrets`, or
  a first-install-only setting (`--address`, `--registry`, `--registry-ca`, `--channel`); a
  re-run's value its input refuses, a required input left
  empty, or a new certificate that does not cover a route's domain; another lifecycle run holding the lock, or a hook's or
  check's container an earlier run left; volumes a restore left half restored; a required input
  missing or a value its input refuses; ports in use, a front port that is an L4 route's, an L4
  route bound to an address the VM does not have, an existing `tls/`, `--ports`/`--address` or
  `--http-port`/`--https-port` in the wrong TLS mode (the fix of an existing `tls/` is to move it
  away). Refused without a fix on the VM — no step of its verbs is sure to clear them, so the
  reason names what is wrong alone: a re-run by the installer of another release than the one
  installed (`<dir> runs <name> <v> (revision <r>), and this OS's installer carries …`), an
  upgrade by an OS installer whose release comes before the one installed (`<dir> runs <name> <v>
  (revision <r>), after this installer's …`), the boot's upgrade across a schema baseline when the
  install runs another release than the one `reset-db --new-baseline` confirmed (`… which was
  confirmed: nothing was wiped`), another project's install or one kept by another installer
  name, and a directory holding another project's `compose.yaml`. A verb run before the first
  install (`<dir> holds no install`) has the fix `sudo <short>-stow install`. On `upgrade`: `--given` or `--kit`;
  `--version V` refused here (`upgrade --version V: refused, the install went back from …`, or
  `… is not one this VM, which runs …, can be upgraded to …`); no terminal to confirm on without
  `--yes`; and what the host daemon refuses, below. On `rollback`: no terminal to confirm on
  without `--yes`, and what the daemon refuses. An operator's "no" at a prompt (`aborted`:
  `install`'s form, `upgrade`, `rollback`, `restore`, and on the operator's machine `vm
  create`'s confirmation) is a refusal too. Every verb that asks the host
  daemon exits `3` on an error answer marked `refused` (a refusal, the daemon having changed
  nothing; its `fix` when it has one) and `1` on any other: the daemon refuses an upgrade to a yanked release (the
  channel's, or `--version`'s), to a version or revision not published on the channel, to one
  no key the OS's `<short>-stow` trusts signed, to one that does not come after the OS's
  release, to one published without an OS bundle, to one the install went back from, to one at
  another schema baseline, to one the boot into it would refuse (the boot's refusal, `…\nthe
  boot into <tag> would refuse this upgrade (it is given no input), so its OS is not written`,
  or `(it is given only the inputs this upgrade gives)` when it gives some, with the fix it has
  on the VM: a re-run of the install for what the install records — `sudo <short>-stow install
  --tls MODE`, `--set <input>=<domain>`, or `--cert FILE --key FILE` for a certificate that covers
  a route the release adds —; for a required input the release adds that the upgrade does not
  give, ``sudo <short>-stow upgrade [--channel C] --version <v> [--unordered] --set KEY=VALUE` (or --set-file KEY=PATH, --answers FILE)
  gives each to the boot into the release``; none where the Docker fix is a flag the VM's upgrade
  does not take, such as a port), and while a restore left the
  volumes half restored; an upgrade of an install whose kept `<short>-stow` is not the installer
  of the release it runs (another release's or revision's, none it reads, or none at all),
  whatever the order of that release and the OS's (`<dir>/<short>-stow is not the installer of
  <name> <v> (revision <r>), which the install runs: …`, no fix: an `upgrade --version` finds a
  version's latest revision, not the one the install runs); a rollback when the VM runs the
  passive system already, when there is no passive system or no previous release kept, when the
  install runs another release than the OS's (no fix), when the install is another project's or
  is kept by another installer name (no fix), while another
  lifecycle run holds the install's lock or a hook's or check's container an earlier run left is
  there, while the volumes are half restored, when the kept previous release is not one release
  (its installer, its record and its `.env` name others: look into the kept directory) or its
  installer does not read its own release, and when the rollback check says no (a rollback
  barrier since the upgrade, or a newer schema the previous release does not read); and on any
  verb a refusal of the Docker shape's that its handler runs (another run holding the install's
  lock), with the fix it has on the VM or none. A job running, a reboot scheduled, a boot not judged yet, a
  daemon that does not answer: failures (`1`). Once
  `upgrade`'s or `rollback`'s job started, anything that stops the verb is a failure, a refusal
  answered while it follows the job included. `boot-rollback` starts the database first, its
  first change, so the rollback's own check can read it: a directory holding no install exits
  3, and every refusal after the start (no previous release, a kept release that is not one
  release, a kept installer that carries another release or none, another schema baseline,
  volumes half restored, a rollback barrier since or a newer schema the previous release does
  not read) exits 1; with no database service, or when it finishes an upgrade or a rollback a
  reboot stopped (it starts nothing first), the rollback's refusals exit 3 as `rollback`'s.
  Refused for the schema, it names how to load the upgrade's dump from there: this older OS
  restores nothing into the newer release, so `sudo <short>-stow upgrade [--channel CHANNEL]
  --version <v>` first writes the installed release's OS again and reboots into it, then `sudo
  <short>-stow restore --input …` loads the dump.
  `boot` exits 1 on any refusal it raises, a boot changing the install from its first step (an
  install whose kept `<short>-stow` is not the installer of the release it runs says so, naming
  no way out), and
  on whatever an installer it runs exits with — but `boot-rollback`'s 3 when the OS fell back
  to the release the last upgrade replaced: the rollback check said no before anything changed,
  so the boot exits 3 too, claiming no change, unless the boot itself removed a mark before it
  (an upgrade's, or a new baseline's naming another release): it then exits 1. A refusal raised after a run's first change is a
  failure (1). A rollback (`boot-rollback`) whose start fails after the files went back exits
  1, whatever the kept installer's boot exited with, and names the directory the release left
  is kept in.
- The health gate: after the boot, `<name>-health.service` runs `<short>-stow health-gate` (as
  root, hidden from the help), which judges the boot by Kairos's boot assessment (GRUB images).
  An upgrade enables the assessment; GRUB, booting the active system with it enabled, marks the
  attempt (`enable_boot_assessment` and `boot_assessment_tentative`, both `yes`, in
  `/run/initramfs/cos-state/boot_assessment`), and a boot that finds the attempt marked boots the
  fallback entry — the passive system — with `upgrade_failure` on its command line
  (`/run/cos/upgrade_failure`). A boot of the active system with both set is on trial. The gate
  polls every `poll_s` until `deadline_s` (`shapes.kairos.health_gate`), or until
  `deadline_after_reset_s` in the boot that crosses a schema baseline (`reset-db --new-baseline`),
  whose database is made afresh: the boot is healthy when
  `<name>.service` did not fail, the install runs the release this OS carries, and it is ready (as
  `health` judges). Healthy, a boot on trial is marked good (both cleared, the partition
  remounted read-write meanwhile); a failure to mark it fails the gate, as the next boot would
  fall back. When `<name>.service` failed, the reason is the error its installer ended on in
  this boot (`<name>.service failed: <error>`, read from the installer's own lines of the unit's
  journal: an `error:` line among their last 8, with the lines it goes on with; when it is an
  installer the boot ran that exited, `… exited with status N (<that installer's error>)`), or,
  when they end on none (the run killed, or the journal unread), `<name>.service failed (its
  journal, in the failed boot's diagnostics as boot.log, tells why)`: the verdict, `status` and
  `failed-boot.json` carry it. Not healthy by the deadline (at once when
  `<name>.service` failed), the gate keeps
  diagnostics in `/usr/local/<name>/failed-boots/<N>-<version>-r<revision>/`, `<N>` (six digits)
  one past the last one kept, whatever the clock says
  (`failed-boot.json` — the release, the time, why —, `boot.log`, the boot unit's journal of this
  boot, `ps.json`, the services as the failed judgement's `compose ps --all --format json` listed
  them (listed then when it did not), and `logs-<service>.txt`, each service's last 500 lines; the
  last 5 by `<N>` are kept, a directory of no number counted the oldest)
  and fails. On trial, it first runs the rollback the passive system's boot would run, dry: when
  the database refuses it (a rollback barrier since the upgrade, or a previous release that does
  not read the newer schema), falling back would leave a release that cannot start, so the gate
  keeps this system — marks the boot good, records why in `failed-boot.json` (`kept`), and
  `status` shows it under the failed boot (`kept on this system, as going back is refused: …`)
  — and does not reboot. Otherwise a boot on trial reboots, unless there is no passive system
  (`/run/initramfs/cos-state/cOS/passive.img`), and Kairos boots the passive system, whose boot
  goes back to the release the upgrade replaced. Off trial (a boot of the passive or recovery
  system, a boot after no upgrade, or an attempt GRUB did not mark) nothing reboots, so a failure
  never loops. A reboot before the gate marks a boot on trial good is a failed attempt too: the
  next boot falls back. The fallback sticks: every later boot boots the passive system, until an
  upgrade.
  With no install yet, the gate judges nothing, except on the OS a first boot came to (its
  settings naming a newer release, or an `upgrade` before the first install writing it): its
  boot on trial is marked good, whatever `<name>.service` did, as the passive system holds no
  install to go back to and its boot would stop at the switch's mark (`<dir>.os-switch`, naming
  the release by version and revision; the first boot on an upgrade's OS writes it too). A first install waiting for what `vm create` gives over SSH,
  or failed, is then run again on this OS. Its first install unhealthy while no previous release
  is kept, it is kept as when going back is refused (with the mark removed, it falls back as any
  other). On a boot not on trial whose install, made again by `--secrets`, awaits its data
  (`status`'s `awaiting its data`), the gate does not judge the stack's readiness — a service may
  hang on the data the backup holds, and `restore`, `provision` or `reset-db`, which ends the wait,
  judges it —: `<name>.service` not failed and the install at this OS's release, the boot is
  `healthy`, the gate's journal saying `the install awaits its data (made again by --secrets): its
  readiness is not judged until restore, provision or reset-db ends the wait`; `health` still
  answers the readiness it reads. A boot on trial is judged whole, as any: an upgrade while the
  install awaits its data goes back when its stack's readiness needs that data (restore it first). Each judgement is a
  `boot.judged` entry of the event journal (below).
- Every other verb asks the host daemon, `<name>-hostd.service` (`<short>-stow hostd`, root, hidden
  from the help; its hidden `--group`, default `admin`, names the socket's group, empty for root
  alone; its hidden `--issue-dir`, default `/etc/issue.d`, the console banners' directory, which a
  test running the daemon on its own host moves), on the unix socket `/run/<name>/host.sock`: the socket is `root:admin` 0660 in a 0750
  directory (`root` alone, 0600, on a host without that group, which the bundle creates). Each
  socket the daemon serves (this one and the app socket) is made as `.<socket>.<pid>` beside it,
  given its owner and mode, then renamed into place: it appears listening, already restricted, and
  a daemon stopping removes it unless a restarted one replaced it. Until
  `<name>.service` ran (its state is `active` or `failed`, or `inactive` with no start queued —
  skipped, stopped, or a dependency failed — as `status --json`'s `boot_settled` judges it: before,
  the boot is queued, or is installing, upgrading or going back; a host without that unit has no boot to wait for), `upgrade`, `rollback`, `provision`,
  `restart`/`stop`/`start`, `backup run`, `kit create` and `kit check`, `reset-db`, `secrets rotate`, `secrets set`,
  `restore` and `restore --input` are refused; `upgrade`, `rollback`, `reset-db`, `secrets rotate`, `secrets set`,
  `restore` and `restore --input` also until `<name>-health.service` judged the boot (its state
  is `active` or `failed`, or `inactive` with no start queued, by the same rule). `restart`/`stop`/`start`, `reboot` and `shutdown` are refused while an install,
  upgrade, rollback or provision holds the install's lock — but `reboot` and `shutdown` are not
  while the boot runs, so a hung boot can be power-cycled (the next boot finishes what it
  stopped). The boot waits up to 10 minutes for an operator's run to release the lock. A verb
  needing the install answers that `sudo <short>-stow install` makes one until it exists — but
  `updates` and `upgrade`, below, which also serve a VM whose first install was refused.
- `updates` reads the channel's pointer in the install's registry (`--version V`: V's latest
  revision on the channel) with the pull account, refuses it unless it is signed by a key the
  OS's `<short>-stow` carries (when it carries any), and says whether it comes after the OS's
  release (by the scheme the release records; revisions order one version), with its changelog;
  a release the install went back from (`.stowage-failed/`) is not offered (`no upgrade on
  <channel>: the install went back from <release>, and the boot does not upgrade to it again: a
  new revision of <version> is the way forward`). On the passive
  system (a boot that failed went back to it), the release it runs is offered too (`rewrite` in
  JSON; `<release> on <channel>: the VM runs it from the passive system (a boot that failed went
  back to it); an upgrade writes it to the active slot again`): `upgrade` then writes its OS to
  the active slot, which held the release that failed, without a backup or the checks below, and
  its boot `runs it from the active slot again`. When the channel offers nothing to upgrade to
  (most often the release that failed, not offered again), `updates` adds `the VM runs the passive system (a
  boot that failed went back to it): `upgrade --version <v>` writes <v>'s latest revision (<v>
  (revision <r>) again when it is that one) to the active slot` (`passive` in JSON); when the
  install runs another release than the OS (a crossing whose boot fell back), it names that one
  instead (`the install runs <v> (revision <r>), which this OS (<v'> (revision <r'>)) does not
  carry: `upgrade --version <v>` writes its OS`, never with `--unordered`: the release the install
  runs is never refused as unordered; `installed` in JSON), and the passive system's
  own release is not offered. Before the first
  install (none made, or one refused), it reads the channel and registry of the first install's
  settings (`/etc/<name>/install.yaml`: `channel`, `registry` and `registry_ca`, else the
  release's registry), `--channel` naming one when they name none (`the install follows no
  channel: name one (--channel)`).
- `upgrade` shows the same, asks to confirm on a terminal (without one, `--yes` is required),
  and exits 0 without writing anything when there is nothing to upgrade to. With `--version V`,
  a release it refuses to write exits 3, refused (`upgrade --version V: refused, the install went
  back from <release>; publish a new revision of V to upgrade to it`, or `refused, <release> is
  not one this VM, which runs <release>, can be upgraded to: yanked, published without an OS
  bundle, or not after it`), the release the OS carries already aside
  (exit 0), so a script that asked for V tells "nothing to do" from "refused". To upgrade,
  the daemon runs `kairos-agent upgrade --source oci:<prefix>/<name>-os@<digest>` — the
  release's bundle by digest, pulled with the pull account given in a private Docker config, root's
  alone, removed afterwards — writing it to the passive slot, and reboots after 30 s
  (`--no-reboot`: the next boot runs it); the answer names the job's target. The job ends, `done`,
  as it schedules the reboot; a reboot that then fails leaves the job `done`, adds the failure to
  its log, and is journaled as a `reboot.cancelled` naming the job. The boot then upgrades
  the install. The job writes `/run/<name>/os-written` (the target's tag; a reboot removes it)
  before `kairos-agent` runs, and keeps it when the job fails (`kairos-agent` may have moved the
  running system to the passive slot already): until a reboot, another `upgrade` and `rollback`
  are refused (another upgrade would replace the running system's copy in the passive slot), and
  so are they when the mark cannot be read. A job whose `kairos-agent` said the state partition
  has no room for the new system's image (`not enough free space on the state partition`, before
  it writes anything; the job then logs `the new system does not fit the state partition this
  machine was installed with`, which holds the system images alone: back the machine up to a
  file (`backup run --output FILE`), install it again from this release's disk, installer or netboot
  files, and give the new install that backup (`restore --input FILE --identity FILE`)), it failed writing that image (`Failed
  deploying image to file`: a pull that failed) or refused that system
  (`refusing to upgrade: target KAIROS_INIT_VERSION`: built by an older kairos-init), never that it
  handed the upgrade's finalize to it (`Handing off upgrade finalize to target kairos-agent`), with
  both system images (`cOS/active.img`, `cOS/passive.img` on COS_STATE) as they were, removes the
  mark, as does a job that fails staging the marks for the boot into it (`kairos-agent` never
  run): what it staged is put back as it was (the running release's own pending crossing, its
  inputs), it logs `kairos-agent moved no system` (or `kairos-agent did not run`) `: this system
  stays the active one, and the next upgrade or rollback needs no reboot`, and the next job needs
  no reboot; when what it staged cannot be read first or put back, or the mark cannot be removed,
  the mark stays, logged with the error and `reboot before the next upgrade or rollback`. When the boot assessment still marks an attempt (after a fallback or a
  `rollback`), the job clears the mark once the new system is written (`boot_assessment_tentative`
  emptied), so the next boot tries it on trial; a failure to clear it fails the job, without a
  reboot. It is refused for a
  yanked release, one that does not come after the OS's, one published without an OS bundle, one
  the install went back from, and one other than the release confirmed (published meanwhile).
  Under a `command` version scheme, which the VM cannot run, `--version V` naming another version
  than the release the install runs (before the first install, the OS's) as written is refused
  (409, `<name> orders its versions with its own command, …`, fix `run the same command again
  with --unordered added (only if you checked V comes after <installed>), or a plain upgrade (the
  channel's release)`) unless `--unordered`, as on Docker ([installer](installer.md)); `updates`
  still offers it (`needs_unordered` in its JSON when `--version` names such a release).
  `<short>-stow` refuses it itself, before showing it as available and asking for confirmation, when the release `--version`
  finds is under such a scheme, after its other refusals (yanked, left by a rollback, not after
  the OS's), which tell their own reason. `--unordered` without `--version` is refused
  (`--unordered is for --version: a plain upgrade follows the channel, …`) before the daemon is
  asked, by the daemon too (400), whoever asks. `unordered` is the operator vouching for the order
  (the reason: `unordered is the operator's: the operator alone vouches for an order this daemon
  cannot check`): the app socket refuses it (403, fix ``run `sudo <short>-stow upgrade [--channel
  C] --version V --unordered` over SSH``, with the request's version and channel), as
  `skip_backup`; to the app, the refusal of a version that needs it names that command over SSH
  in place of `run the same command again with --unordered added`.
  Before the job starts it fetches the target's installer (`<prefix>/<name>-installer@<digest>`,
  by the digest of its signed manifest, the payload checked to carry that release; a copy under
  `<dir>/.stowage-next-*`, removed after; the daemon logs `fetching the installer of <tag> to check
  it against the install, before its OS is written`; `updates --json` answers `checks_installer`
  when an upgrade makes this check — not before the first install, for a rewrite, or to the
  release the install runs — and `upgrade` then prints `checking <v> (revision <r>) against the
  install: its installer is downloaded first` before it asks), reads its spec
  without running it, and refuses a release at another schema baseline, read from that installer
  whichever Stowage built it (409: `<name> <v> starts schema baseline <n>, and the install runs
  <name> <v'>, at baseline <m>: its data cannot carry over, so it moves to <v> only with its data
  wiped: `sudo <short>-stow reset-db --new-baseline --version <v>` wipes it and installs <v>; its
  OS is not written`, with `--channel C` before `--version` when the upgrade was asked with one,
  and `--unordered` after `<v>` when that release is under a `command` scheme and `<v>` is not the
  version of the release the install runs; the same words as Docker's and Kubernetes' refusal).
  When the release was published by the Stowage the host daemon was built with, it also checks the
  upgrade's front and inputs as the boot would, given only the inputs the upgrade gives (below): a
  route it could not decide, an input the release adds that is required with no default and not
  given, or a given input the release does not add, is refused then (the L4 routes' ports are
  still the boot's to check) (409: `<why>\nthe boot into <tag> would refuse this upgrade (it is
  given no input), so its OS is not written`, or `(it is given only the inputs this upgrade
  gives)` when it gives some), rather than by a boot that would fall back. A
  release another Stowage published (another version, or another build of the same one), or whose spec this daemon's Stowage does not read, is left to
  the boot into it, which judges with its own rules and falls back on a refusal; the daemon logs
  why and answers it — the dry run's `unchecked` (printed `not checked here: …`), the job's log
  (`<tag> was published by Stowage <s>, and the host daemon is Stowage <s'>'s: the boot into it
  judges whether it takes the install's values, with its own rules, and on a refusal falls back to
  the release the install runs`; or `<tag> was published by another build of Stowage <s> than the
  host daemon's: …`; or `the installer of <tag> carries a spec this Stowage does not
  read (…): …`), its baseline checked all the same. When this Stowage reads that spec, what its own
  rules would refuse follows (`; the host daemon's rules would refuse it: <why>`), so a dry run
  names, say, an added input the upgrade does not give; the boot's rules decide. An installer that cannot be fetched is a 502
  (`the installer of <tag>: …`). An upgrade removes the mark a `reset-db
  --new-baseline` left whose OS never booted (`/usr/local/<name>.new-baseline`, below).
  The inputs the release adds are given to `upgrade` as on Docker: `--set KEY=VALUE`,
  `--set-file KEY=PATH` (a file input's file) and `--answers FILE` (`KEY: value`, or `KEY: {file:
  PATH}`; `--set` and `--set-file` win over it; a `tls` section is refused, as the upgrade keeps
  what the install records), read by `<short>-stow` on the VM and sent with the request
  (`inputs`, `KEY: value`, a file's content as the install records it; the request body may then
  be up to 1 MiB and 64 KiB; inputs over 1 MiB as sent are refused before the daemon is asked,
  `the inputs given are N bytes, over the 1048576 an upgrade carries`, fix: give the upgrade
  those the release requires, the rest by a re-run of `install` once it runs). When `updates`
  says the upgrade takes no input, inputs given are refused before the question, as the daemon
  would: before the first install or for a rewrite, `an upgrade to <v> (revision <r>) adds no
  input to the install: …` (as below); else `an upgrade to <v> (revision <r>) takes no input: its
  boot takes none an upgrade gives (published by a Stowage before 0.43.0, or one it does not
  record)`. Only the inputs the release adds are taken: a recorded one is
  refused (`KEY: recorded at the install, and an upgrade keeps it …`, a re-run of `install`
  changes it), one it does not add too (`no input this release adds is named KEY (it adds: …)`),
  as the boot into it would refuse them. The app socket refuses `inputs` (403, `inputs are the
  operator's: upgrade --set, --set-file or --answers over SSH`), and so does an upgrade that does
  not move the install to another release (409, `<name> <v> (revision <r>) adds no input to the
  install: …` — before the first install, which takes its inputs from its settings, `vm create
  --set`; to the release the install runs; or a rewrite). The job stages them, before
  `kairos-agent` runs, in `/usr/local/<name>.os-upgrade-inputs` (root's alone, mode 0600, with the
  release they are for and the `--channel` the upgrade was asked on; never logged), replacing what
  an earlier upgrade staged; an upgrade that gives none and names no `--channel` removes that
  file. A dry run stages nothing. The boot into that release gives them to
  its upgrade as `--set` gives them, then removes the file whichever way the boot goes, so a value
  stays in the install's records alone; after a boot that refuses (its health gate goes back), a
  later upgrade gives them again. A boot of another release leaves the file to the boot into its
  release (logged `… holds what an upgrade gave release <v> <r>, not this OS's <v'> <r'>: left
  out` when that boot would upgrade), as does the installer of the release the install runs,
  which the boot runs first; so does a boot that cannot read it, refusing with the file's error;
  the next upgrade replaces or removes it. A `reset-db --new-baseline` job replaces it too, as the
  OS it writes replaces the one the inputs were for, with the inputs it gives the boot that
  crosses and its `--channel`, or removes it when it gives neither; a job whose OS write fails keeps it, as
  `kairos-agent` may have moved that OS to the passive slot already. A boot whose upgrade misses a
  required input the release adds refuses (``missing required input(s) the release adds, which
  the upgrade did not give: KEY (Prompt): `sudo <short>-stow upgrade [--channel C] --version <v>
  [--unordered] --set KEY=VALUE` (or --set-file KEY=PATH, --answers FILE) gives each to the boot
  into the release``, naming the channel the upgrade was asked on and `--unordered` under a
  `command` version scheme), and so does its host daemon's check before the OS is written; a
  value an input's check refuses (an added route's domain left empty, say) names the same
  command (``…: give each a value its input accepts: `sudo <short>-stow upgrade … --set
  KEY=VALUE` (or …) gives it to the boot into the release``), in the refusal's reason and its
  fix. Where that upgrade can give no input, the refusal says why instead, with no fix: the
  daemon's check of a release another Stowage before 0.43.0 published (`<tag> was published by
  Stowage <s>, whose boot takes no input an upgrade gives: it is reached only by a release that
  requires none`), and the boot on a VM whose OS, the one it goes back to, an earlier Stowage
  built (`the OS the VM goes back to was built with Stowage <s>, whose upgrade gives no input:
  upgrade it first to a release built with Stowage 0.43.0 or later that requires none`).
  The health gate's verdict carries the boot's refusal. A `reset-db --new-baseline` gives the
  release it installs the inputs it adds the same way (below): its plan and the boot that crosses
  refuse a missing one naming that command (``missing required input(s) the release adds, which
  reset-db --new-baseline did not give: KEY (Prompt): `sudo <short>-stow reset-db --new-baseline
  [--channel C] --version V [--unordered] --set KEY=VALUE` (or --set-file KEY=PATH, --answers
  FILE) gives each to the boot into the release``), and a value an input's check refuses so; or
  say why it gives none, with no fix: the daemon's check of a release another Stowage before
  0.45.0 published (`<tag> was published by Stowage <s>, whose boot takes no input
  reset-db --new-baseline gives: it is reached only by a release that requires none`), and the
  boot that crosses on a VM whose OS, the one it goes back to, an earlier Stowage built (`the OS
  the VM goes back to was built with Stowage <s>, whose reset-db --new-baseline gives no input:
  upgrade it first to a release of its own schema baseline built with Stowage 0.45.0 or later,
  then cross from there`). Inputs
  for a release published by a Stowage before 0.43.0, other than the one the host daemon was
  built with, are refused (409, `<tag> was published by Stowage <s>, whose boot takes no input an
  upgrade gives: nothing is staged`, fix: upgrade without them, then give them by a re-run of
  `install` once it runs — an input it requires with no default fails that boot), as that boot
  never reads them; `updates --json` answers `takes_inputs` when an upgrade to the release it
  offers takes inputs, so a program tells before it gives any. With nothing to upgrade to, inputs given are refused (exit 3, `there is
  nothing to upgrade to, so no release takes the inputs given`) rather than left unused. The VM's
  upgrade is judged and staged by the host daemon of the OS it runs: one built before Stowage
  0.43.0 takes no input (its `<short>-stow` refuses `--set` on `upgrade` as unknown), so a VM on
  such an OS first upgrades to a release built with 0.43.0 or later that adds no required input,
  then to the one that does.
  Before the first install, it reads the release as `updates` does, takes no backup, records the
  release (its version and revision) in `/usr/local/<name>.os-upgrade` before `kairos-agent`
  runs (the first boot on that OS also writes the switch's mark, `<name>.os-switch`, which the
  health gate reads; the upgrade's own is removed once the first install is made, by that boot or
  the next one finding an install, so a later first install follows the settings again), refuses a `--channel` other
  than the settings' one (`the first install follows <channel> (its settings)`) and an operator's
  first install still running (`an install is running: wait for it to finish`); the boot into
  it (`the boot makes the first install`) makes the first install of that release from the
  settings: a boot on the OS of the release that file names does not write the OS of the
  release the settings' `release` names (it logs that `upgrade` wrote this OS's release since).
  So a release fixing what a first install was refused for (a revision of the same version
  included) reaches the VM without making it again; a Docker host's daemon answers `not
  installed yet`.
  `<short>-stow` prints the job's log as it runs (a carriage return ends a line too, a line is cut
  every 4 KiB, a blank line is kept; the daemon keeps at least a job's last 2000 lines), and fails
  when the job fails or when the daemon's job is another (`status` then tells how it went). Every
  verb that starts a job (`upgrade`, `rollback`, `reset-db`, `backup run`, `backup verify`,
  `restore`, `secrets rotate`, `secrets set`) follows it this way (a daemon that is stopping starts
  none: 503, `the host daemon is stopping`), telling it from any other by the `started`
  its 202 carries — another job of the same kind and target is another job. Between two reads of
  the log it waits on the event journal from the 202's `events`, so a job's end is seen at once,
  and read from the journal when reading the job again then fails in any way (the daemon gone,
  an error answer, an answer that does not decode — the daemon stopping for the job's reboot), or
  when the next job (the timer's backup, woken by that end) took the slot before it: a job done
  answers as done (with its `result`), a job failed fails with its error, and the verb says `the
  <kind>'s last log lines were not read: its end is the journal's (<short>-stow events)`. A
  `job.lost` read is likewise the answer, whatever reading the job again then meets. A job the daemon
  no longer holds and whose end the journal does not hold fails the verb: `<kind> <target> lost: <reason>` when the journal's `job.lost`
  names it (the daemon restarted), else naming the job the daemon holds, or none. A job that ends
  `done` having scheduled its reboot or power-off (an upgrade's, a rollback's: `GET job`'s, or its
  `job.ended`'s, `reboot`) ends the verb there — the verb runs on the VM, which that reboot
  stops, so it never follows the reboot. It prints `<kind> done: the VM reboots in <drain> s to
  run it — after it, <short>-stow status and <short>-stow events tell how it went`, exits 0 and asks the
  daemon nothing more. The drain is counted down only when `GET job` told the end and the drain
  is not 0 (a rollback's 5 s included): otherwise the line says `the VM reboots to run it`, whatever the
  next request met (the daemon's absence never tells a reboot under way). A power-off says
  `the VM powers off in <drain> s, and its next start runs it — after that start, …` (`powers
  off` likewise). The reboot's outcome is the event journal's: another boot's
  `boot.started`, a `reboot.cancelled` naming the job (`systemctl reboot` failed, or the daemon
  restarted in the drain), the health gate's `boot.judged` — on the VM, read after the boot with
  `<short>-stow status` and `<short>-stow events` (the journal keeps its entries across the reboot). The
  host API is served only on the VM (its operator socket, and the app socket mounted into the
  stack's services `host_api` names): such a service, and what it serves to clients off the VM,
  reads `GET /v1/events` again once the VM is back, from the number it held. Each request the follow sends is given its wait and 2 minutes to be
  answered, then counts as the daemon not answering, so a daemon that takes a request and never
  answers cannot hold a verb. A verb stopped by a signal answers from the job's end when it read
  it: a job failed fails the verb with its error, a job done exits 0 (with the line above when it
  scheduled a reboot); a job lost it read fails with its reason. Otherwise, interrupted (Ctrl-C,
  SIGTERM, SIGHUP, SIGQUIT), a verb fails (`interrupted before …`) and never reports the job as
  done: `status` and `events` tell how it went. So a job-following verb exits 0 when its job ends
  `done` (a reboot it scheduled included), and non-zero when the job failed or was lost; when
  the daemon holds another job or none and the journal does not hold the job's end; when, before
  the job's end or loss was read, the daemon cannot be reached, a request's bound runs out, or
  `GET job` answers an error or an answer that does not decode; when `GET job` answers a state
  other than `running`, `done` or `failed` (`the job is <state>`); or when the follow was
  interrupted. A 202 whose `events` is `null` (its start could not be journaled) is followed by
  the job's log alone, never the journal, which the verb says first (`the event journal does not
  hold this <kind>'s start (<events_error>): …`): a job's end is then only `GET job`'s, and a
  daemon gone during the job fails the verb.
- `upgrade --dry-run` and `rollback --dry-run` ask nothing and change nothing: the daemon runs
  every check the verb runs before its job starts — the release confirmed, the boot judged, no
  job running and no reboot scheduled, no system written that no boot ran yet, no volumes half
  restored; for `upgrade` the checks the boot into the release would refuse, for `rollback` the
  install's own `rollback --dry-run` — and answers the plan instead of starting a job: no backup,
  no OS written, no reboot. What only the job does is not tried: the OS bundle's pull
  (`upgrade`), the boot assessment's write and the reboot (`rollback`). The run prints `dry run:
  every check passed; …; nothing changed` and exits 0 (`--json`: `result` `nothing`); a check
  that says no exits 3, refused (`--json`: `refused`), as the verb does; a failure (the registry
  not reachable, a read that fails) exits 1. A check that holds now may not when the verb runs
  (another job, a restore).
- Every verb the daemon serves answers "not now" as a refusal, exit 3 (`--json`: `refused`, its
  `fix` naming what to wait for), nothing changed: a job running, a reboot scheduled, the daemon
  stopping, the boot not over or not judged yet, an install, upgrade, rollback, provision or
  reset-db holding the install's lock, a system written that no boot ran yet; `upgrade` and
  `rollback` also another release than the one confirmed, `upgrade` before the first install
  another channel than its settings', `rollback` on the recovery system. A state that cannot be
  read (the gate's, the written system's mark, the system the VM runs) is a failure, exit 1.
  `rollback --dry-run` prints the install's own rollback dry run's lines, as the job logs them;
  `upgrade --dry-run` says whether a backup comes first, the slot written (the passive one; the
  active one for the running release written again) and, with `--no-reboot`, that the next boot
  runs the new system.
- `rollback` goes back to the release the last upgrade replaced by booting the passive system,
  which carries it: the daemon checks that the VM runs the active system (refused on the passive
  one: there is no earlier one, and on recovery), that the install runs the release this OS
  carries, that a passive system and a previous release (`.stowage-prev/`) are kept, that no
  upgrade began to write a system no boot ran yet (`--no-reboot`, or an upgrade that failed:
  the running system may be the passive one now; see `os-written` under `upgrade`), and runs the
  install's rollback dry (`rollback --dry-run`'s checks: refused when the database carries a
  rollback barrier since the upgrade, or moved past a release that does not read a newer schema,
  naming the snapshot to restore instead). `<short>-stow` shows the release the passive system
  carries, asks to confirm on a terminal (without one, `--yes` is required) and follows the job:
  in order:
  1. after 30 s the checks run again and the install's lock is taken, held to the reboot: a check
     that no longer passes, an install, upgrade, rollback, provision, reset-db or service action
     holding the lock, or a boot assessment that cannot be read fails the job (`nothing changed:
     …`) before anything is written;
  2. the job ends, `done`, with its reboot 5 s out: `rollback` answers from that end (exit 0 once
     it read it), so run over SSH it prints its result before the reboot stops its session;
  3. 5 s later it marks the boot assessment as after a failed attempt (both variables `yes`), so
     GRUB boots the fallback entry from then on, and runs `systemctl reboot`; the boot of the
     passive system takes the install back.

  Nothing is marked before step 3: a daemon stopping in the drain fails the job (`nothing changed:
  the host daemon stopped: …`); one stopping in the 5 s, or as the marks are written, runs no
  reboot, leaves the next boot as it was and journals `reboot.cancelled` (`the daemon stopped
  before the reboot`, with whether the marks were put back); one killed before it could is told by
  its next start in the same boot (`the daemon restarted before it`). Marks written whose partition
  then stays read-write are written: the reboot runs, the job's log saying `the boot assessment is
  marked, its partition left read-write (<error>)`.
  When the marks cannot be written, or the reboot fails, they are put back as they were and the
  job stays `done`: the journal's `reboot.cancelled` names the job, and its `reason`, like the
  job's log, says whether putting them back worked — `marking the boot assessment failed: <error>`
  or `systemctl reboot failed: <error>`, then `: the boot assessment is put back as it was,
  nothing changed`, `: the boot assessment is put back as it was, its partition left read-write
  (<error>)`, or `; putting the boot assessment back failed too, so the next boot may choose the
  passive system (<grubenv>): <error>` — read with `<short>-stow events`. It is refused for a release other than the one confirmed.
- `health` answers whether the install is ready, as the health gate judges it (every service up,
  the health provider's answer); not ready, it fails with the reason (`error: not ready: <reason>`,
  exit 1). Ready, it prints `ready` (exit 0); with `--json`, `{"ready": bool, "reason": "..."}`
  either way, `reason` left out when ready, the exit status as without it. Until the boot is over, as
  `status --json`'s `boot_settled` judges it ([machine interface](machine-interface.md)), it is not
  ready, with no check: while `<name>.service` runs (`the boot is still bringing the install up
  (<name>.service is <state>)`), then until `<name>-health.service` ended (`the health gate has
  not judged this boot yet (<name>-health.service is <state>)`), `<state>` the unit's
  `ActiveState` (`activating`, or `inactive` with its start queued); a state systemd does not
  answer leaves the verdict to the check. Ready thus means the verbs the boot and the gate refuse
  meanwhile (listed under the host daemon above) are not refused for them. Each request reads the
  two units' state; the check itself is shared, as follows. Requests (`health`, `GET
  health` on either socket) arriving while a check runs share it, and its verdict answers them
  for 5 s after it ended, unless a job started or ended or a service verb ran since it began: a
  poll starts no check (with the `command` provider, a container) per request. A check ends,
  not ready, after 90 s plus twice the `command` provider's `timeout_s` (30 s by default), and
  the next request starts another. A probe of a service (the
  `http-json` and `http-status` health providers, the disk-pressure POST) reaches it at its
  address — IPv4, else IPv6 (a network without IPv4) — on the first network by name that gives
  it one and is not `internal: true` (the host
  has no route into an internal network); a service on internal networks alone is not ready.
- `secrets rotate` is the Docker shape's, its three passes (a `finish_check` included, whose refusal
  fails the job: exit 1) and its one pass alike, run by the
  daemon as a job (`rotate`) once the health gate judged the boot (its restarts could fail the
  gate's deadline), on the operator's socket alone; `<short>-stow` refuses a pass the secret does
  not take and asks the one pass's confirmation (or takes `--yes`) before it asks the daemon,
  which refuses (400) a key that is no secret of the release and a pass the secret does not take,
  and (409) an install not made yet, one running another release than the OS's, a boot the health
  gate has not judged and a running job — those after the confirmation; each
  refusal names `sudo <short>-stow`; `<short>-stow` follows it. `secrets set` is the Docker shape's too: `<short>-stow` reads the value as Docker's
  does and sends it to the daemon (`POST /v1/secrets/set`, the operator's socket alone), which
  refuses (400) a key that is not settable and a value Docker's refuses, then records it in a job
  (`secret`) once the health gate judged the boot, followed the same way. `secrets export` is
  the Docker shape's, the daemon writing the encrypted file it answers (and what the export said,
  a front CA it could not read, which `<short>-stow` prints on standard error); a read of that CA a
  lifecycle run cut fails the export, as on Docker. `secrets export` and
  `secrets set` refuse (409) an install running another release than the OS's, whose spec
  names the secrets.
- `exec [--stdin] SERVICE -- COMMAND [ARG…]` runs a command in the service's running container through
  the daemon (`POST /v1/services/<service>/exec`, `{"args": […], "stdin": "<base64>"}`, the
  operator's socket alone; it answers `{"stdout", "stderr", "exit"}`, each output base64 as JSON
  carries bytes, and `"stdout_cut"` / `"stderr_cut"` true when one was cut),
  as `docker compose exec -T`: no terminal; with `--stdin` (`-i`) the command reads
  `<short>-stow`'s standard input (`… | sudo <short>-stow exec -i api -- tar -x -C /data`), read
  whole before the command starts and at most 4 MiB (`--stdin: the input is over the 4194304
  bytes an exec takes: …` above, and the daemon answers 400 to a larger `stdin`, `stdin: <n> bytes, over the 4194304 an exec takes`, and 413 to a body past
  its base64, `the request body is over the <n> bytes it may be`), else none (an
  empty input); its standard output and error
  are printed once it ends, each cut at 4 MiB (said on standard error), and its exit status is
  `<short>-stow`'s. An unknown service is 404, no command 400. As on Docker it takes no lock: it
  runs beside a job (an upgrade, a restore) as `docker exec` would. Interrupting `<short>-stow`
  stops the `docker compose exec`, not always the command in the container.
- `restore OBJECT` loads a backup into the install's database — one kept on the host (`backup
  list` marks it `local`), else the destination's (the VM's destination and rclone config, so
  backups must be configured; with `keep_local` settings an object the host does not keep is
  refused, 404, `<object> is not among the backups kept on the host (\`backup list\` lists them)`): `<short>-stow` reads the age identity that decrypts it
  from standard input (`--identity FILE` instead), asks to confirm on a terminal (without one,
  `--yes` is required) naming the release the install runs, which the request carries, and
  follows the job. For a backup with `volumes` it is refused (409, `reboot first, then restore`)
  while an upgrade's system waits in the passive slot for its boot. The daemon refuses (400, 409) a request without that release or with
  another, an install running another release than the OS's, an object not named as this
  project's backups are (`<name>-<profile>-<UTC time>-<version>-r<revision>.pgdump.age`, or
  `….manifest.age` for a `volumes-age-rclone` backup, the suffix the release's provider gives; no
  path), a backup of another release (a backup restores onto the release whose schema it
  holds), a backup of a profile that does not keep every table's rows (a table list, or an
  `exclude`; one a later release dropped too: the restore replaces the whole database, and
  such a dump holds every table's structure, so the rows it left out would be lost —
  the refusal names the profiles to restore from), an identity that is not one (never echoed), and every verb's refusals until the health
  gate judged the boot. The job takes the install's lock, reads the install again (refusing
  another release, and, before anything is stopped, a provision or schema container an earlier
  run left), refuses, before anything is stopped, a backup missing one of its volumes' archives
  (`has no archive of the volume V to restore with it`), an object nothing proves — the install
  recorded no digest of it (a backup taken on another machine, such as the one this VM replaces, or
  older than the newest 4096 objects recorded) and the backup's seal does not prove it (see "A
  backup's seal" below; the refusal says why) — naming `--unrecorded`, which loads it unchecked
  (said in the job's log) once the operator knows the destination holds only what they wrote, and a disk that
  cannot hold the backup's largest object (`restoring O holds each of its objects in
  <dir>/.stowage-restore-objects while it loads, and the largest, N, is B bytes: the disk has A
  available`). Each object (the dump or manifest, each volume's archive) is then downloaded once,
  encrypted as stored, into a file of that directory (root's alone, removed as the restore ends,
  and as the next one starts), its SHA-256 compared with the one the install's backup recorded
  when it uploaded it (`backup-digests.json`, below), or what it holds with the digest in the
  backup's seal, and that checked copy alone is decrypted
  and loaded: an object whose bytes differ is refused before a byte of it loads (`is not the
  object this install's backup uploaded`: whoever can write the destination changed it — age
  encrypts to public recipients, so it proves nothing of who wrote a backup), whatever the flags,
  the data as it was. The manifest is checked before anything stops, and so is the front's archive
  of an install made again (see "The front's certificates" below), put back then; the dump and
  the volumes' archives as each loads, after the services stopped. It stops every service but the database
  (none to stop: nothing), extracts each volume's archive into a directory of its own at the
  volume's root (`.stowage-restore`, made afresh with the root's owner and mode: it and
  `.stowage-replaced` are names the stack's own data must not use, never extracted from an
  archive; a volume not there is made as the compose file declares it —
  driver, `driver_opts`, labels, and Compose's labels — refused when those hold a `$`),
  streams the object out of the destination (the backup runner's `rclone cat`), decrypts it as
  it streams, and loads it beside the database, never into it: as the migration role — which
  owns the database, may create one (`CREATEDB`) and `SET ROLE` to every owner the dump names, as
  a stack's own Postgres superuser does — through the maintenance database (`postgres`, or
  `template1` for a database named `postgres`), a new database `stowage_restore` (a fixed name)
  made as the stack's Postgres made the database (from `template0`, its owner, encoding and libc
  locale; nothing set at the database's level — `ALTER DATABASE … SET`, its grants — is carried,
  as a stack keeps its configuration in its schemas) takes the archive by `pg_restore
  --single-transaction --exit-on-error`, owners and privileges kept (every role the dump names
  must exist: a role made by hand on the old database is made again first, or the restore fails
  naming it). `--unrecorded` is the operator vouching for each object neither a digest nor a seal proves: nothing
  checks it. A dump's statements, and the functions, triggers and views it defines, run with the
  migration role's rights (a superuser in many stacks), through the load and the hook, migrations
  and schema check after it; a volume's archive replaces the volume's files, their owners and modes
  included, as they are; a volumes-only backup's manifest is read unchecked (the release and
  volumes it names are still checked against the install's). The refusal names the object and
  what it would trust in it (`with restore --unrecorded, the dump is loaded unchecked, its
  statements running with the role <migrate role>'s rights; give it only for a backup you made`,
  `the archive is unpacked unchecked, its files, owners and modes included, replacing the volume
  V's as they are`, `its manifest is read unchecked (…)`), as does the job's log of each object
  loaded unchecked, the role being the one of the release the install runs. The confirmation (the
  question `--yes` answers) says it before anything loads, by kind of object: `With --unrecorded,
  nothing checks what loads: a database dump's statements run with the database's migrate role's
  rights, a volume's archive replaces the volume's files, owners and modes included, as they are;
  give it only for a backup you made.`
  The load never touches the install's database: whatever ends it — a failure, the
  job stopped — the database is as it was (a load that fails drops its database; one left behind
  is dropped by the next restore, which says so). Only once it loaded, and while the job still
  waits, does a second step end the database's sessions (those the migration role may end) and
  swap the two by renaming them in one transaction (under a short timeout of its own, which
  neither the job's deadline nor the daemon's stop cuts, and bounded inside the database's
  container by Postgres — connect, lock and statement timeouts on every step, both legs together
  well within it — so nothing of it still runs when the job reads how it ended; any end but success is judged by whether
  `stowage_replaced`, which only its rename makes, exists: there, it committed and the restore
  goes on; if that cannot be read, the job removes the volumes' staging and says that a
  `stowage_replaced` means it committed, that it holds the data from before the restore, and to
  restore again, which loads and swaps afresh whether it committed or not, dropping it), then, once the stack is up again and provisioned, drop the replaced one (its own
  ten minutes, bounded the same way)
  (`stowage_replaced`; if that drop fails the restore is still done, says so, and the next
  restore drops it); a swap that fails drops the loaded copy (one the job could not see fail is left for the next
  restore to drop). A restore that ends before the swap removes the volumes' staging directories:
  their data is as it was. Once the database is swapped in, each volume's data is replaced by
  what its staging directory holds, by renames alone: the volume's entries move into
  `.stowage-replaced` (made afresh), then the staging's into the root, which takes the archive's
  owner and mode — each volume within ten minutes, every one tried. The volumes that could not
  be are the job's error, naming them (`restore again`): each holds its files split between its
  root, `.stowage-restore` (the backup's) and `.stowage-replaced` (its own), the services stay
  stopped (they would run, and be backed up, on data of two times) and the install still awaits
  a restore. From the database's swap until every volume is in, `<dir>/.stowage-volumes-split`
  marks the install (a swap whose outcome cannot be read keeps it too, with the staging): while
  it is there nothing brings the stack up, writes the data or moves the release — the boot, a
  re-run, `secrets rotate`, `secrets set`, `start` and `restart` (409), `provision`, `reset-db`, `upgrade` and
  `rollback` refuse before changing anything, saying so; the stopped services' containers are
  removed (`compose rm --stop --force`), so no restart policy starts them at a reboot —, no backup is taken (409, an upgrade's first one
  failing), and `status` says `not running` (on Docker `… (or a restore is running)`; the VM's
  daemon leaves it out while its restore job runs). Only a restore again, onto the release the
  install runs, removes it once it finishes: it brings the database's service alone up first
  (`up --detach --wait --no-deps`), and any end short of finishing keeps the mark. Once the stack is up and provisioned, the `.stowage-replaced` directories are
  deleted, each within ten minutes, cut by the daemon's stop (one that is not is logged; the next
  restore's staging deletes it, and what an earlier restore left of `.stowage-restore`). An install that awaited a restore stops
  awaiting it only once the database and every volume are in. If the stack does not come up
  after a swap, the job says so and names the installer's re-run (`sudo <short>-stow install`),
  which starts the stack again and judges it, then `provision`. A restore into an install awaiting
  its data whose wait marker cannot be removed fails before the stack's start and the hook
  (`restored <object> whole, but <marker> could not be removed: …`). A database named `stowage_restore`, `stowage_replaced` or a template is
  refused. Nothing is dropped object by object, so partitioned tables, large objects and
  extensions come back as the dump holds them, and nothing the replaced database held stays. Then, whatever happened, the stack comes up again; after a
  restore that swapped the backup and every volume in, the install no longer awaits one (`.stowage-restore-awaited` goes) and
  the provision hook runs on the restored data (a failure there is the job's, naming `sudo
  <short>-stow provision`). The identity is kept nowhere.
- `reset-db` is the Docker shape's `reset-db` on the install, run by the daemon as a job without
  a reboot: the stack stops, the `data.reset` volumes are deleted (`keep_on_reset` ones and the
  front's certificates stay), the provision hook's record is forgotten, then the stack starts and
  is provisioned as on a first install (`--no-provision` skips the hook). `<short>-stow` asks to
  confirm on a terminal, as the Docker shape asks (without one, `--yes` is required), once the
  daemon's checks passed, and follows the job. The daemon refuses it (409) until the health gate judged the boot, when the install
  runs a release other than the OS's, during another job, and while a reboot is scheduled; the
  job fails on the Docker shape's refusals. The question names the release; the request names
  it, and another is refused, and carries the plan's single-use token. Nothing is dumped first. The app socket serves it too,
  as the whole API.
- `reset-db --new-baseline` crosses a schema baseline on the VM: it finds the release as
  `upgrade` does (`--channel`, `--version`, refused without `--new-baseline`; under a `command`
  version scheme, `--version` naming another version than the release the install runs is
  refused (`… is not known here …`, fix `run the same command again with --unordered added (only
  if you checked V comes after <installed>), or a plain reset-db --new-baseline (the channel's
  release)`; its reason ends `--unordered wipes the data and installs it once you know it comes
  after`) unless `--unordered`, checked by the plan and again by the job and by
  `<short>-stow` before it asks for confirmation, as `upgrade`'s, and refused from the app socket
  (403, fix ``run `sudo <short>-stow reset-db --new-baseline [--channel C] --version V
  --unordered` over SSH``, with the request's version and channel; the plan's refusal of a version
  that needs it names that command too, to the app); `--unordered` without `--version` is refused (`--unordered is for --version: a plain
  reset-db --new-baseline installs the channel's release, …`) before the daemon is asked; `--no-provision`
  is refused with it, as the boot that crosses is given no flag: `provision` runs the hook
  afterwards), which must come after the OS's, carry an OS bundle,
  not be yanked, start another baseline than the install's — both told, read from the two
  installers (`… cannot be told (the daemon's log says why): --new-baseline never wipes on a
  guess`; the same baseline: `… --new-baseline only crosses a baseline; `sudo <short>-stow upgrade`
  moves it`) — and pass `upgrade`'s checks (as `upgrade`, only for a release the
  host daemon's Stowage published; another's are its boot's), given the inputs it gives (below). The question names that release and
  the plan (`write <tag>'s OS and reboot into it; that boot stops <name>, deletes the volumes
  data.reset names, forgets what its provision hook returned, then installs <v>, at schema
  baseline <n> (from <m>), with the same values`, naming the volumes of both releases it deletes
  and those it keeps, and ending with why in parentheses when the values are left to the boot). `--set`, `--set-file` and
  `--answers` give the inputs the release adds, as `upgrade`'s (refused without `--new-baseline`:
  a reset-db resets the release with the values the install records): `<short>-stow` asks the
  plan with them (`POST /v1/reset-db/plan`, the operator's socket alone, as no URL carries an
  input; `GET /v1/reset-db` asks one without — the app's plan carries no token, as only the
  operator confirms, and leaves the operator's plan as it was), which judges them as the boot that crosses takes
  them, and sends them again with the confirmation — another set, or none, is another plan
  (`… showed another plan: look again`) — and the job stages them for that boot as `upgrade`
  stages its own (root-only beside the install, never logged), which takes them and removes the
  file. Inputs without `new_baseline` are refused (400), and inputs for a release published by a
  Stowage before 0.45.0, other than the one the host daemon was built with, are refused (409,
  `<tag> was published by Stowage <s>, whose crossing's boot takes no input a reset-db gives:
  nothing is staged`, fix: cross without the inputs, with a release that requires none it adds). A release the install went back from is refused (`remove
  <dir>/.stowage-failed to cross to it again`). The POST takes the check of the GET that showed the plan when the
  target's installer and the install's `.env` are unchanged, rather than fetching the installer
  again (the check of that GET alone: its token). The job, as `upgrade`'s, records the release
  (its version and revision) in `/usr/local/<name>.new-baseline`, writes the OS and reboots; the boot on that OS runs the
  Docker shape's `reset-db --new-baseline` (no dump, no previous release kept),
  logging `… which reset-db --new-baseline asked: wiping the data and installing it`. A mark
  naming another release is removed by the next boot (its OS was not written, or the health gate
  went back from it); one naming the OS's release stays until the crossing is made, so a boot
  whose crossing failed tries it again (nothing else can ask it from that OS). Should the new
  release fail its health gate, the VM falls back to the passive system with the data already
  wiped: its boot, finding `.stowage-crossed` naming a crossing from its OS's release to the
  install's, refuses (`the install runs <name> <v> (revision <r>), after this OS's <v'>
  (revision <r'>), and keeps no release to go back to (a reset-db --new-baseline crossed to it):
  `<short>-stow upgrade --version <v>` writes its OS again`; with `--channel CHANNEL`, to fill in,
  when the install follows no channel, as in the `upgrade` below), and that `upgrade` checks no
  baseline when it writes the release the install runs; to another release it checks the
  baseline of the release the install runs (its own installer's), not the OS's, and across one
  names `sudo <short>-stow upgrade --version <v>` (the install's release back first: `reset-db` resets the OS's
  release; never with `--unordered`, as it names the release the install runs), then `sudo
  <short>-stow reset-db --new-baseline` (with the upgrade's `--channel`, and `--unordered` when the
  release it finds is under a `command` scheme and is not the release the install runs). A later OS
  boots as an upgrade like any. The plan resolves what that boot would wipe (both releases' `data.reset`) before the OS
  is written, and refuses one it cannot tell.
- `network` shows the primary interface (the primary role's NIC on a VM naming its NICs by role,
  whatever link holds the default route, or none does; else, or while no NIC has that name, the
  wired link — an `en*`/`eth*`, or the bond or bridge of one — of the first default route on one,
  else the first that is no port of another, else the default route's link; never one that plays another `host.interfaces`
  role; a VLAN, or a bridge over a bond, made outside Stowage is not told from its lower link: name
  the primary by its role there), its
  MAC, its global IPv4 and IPv6 addresses (static, leased or from router advertisements; an IPv6
  one once duplicate address detection passed), the gateways of its own default routes (IPv4's, then each IPv6
  default route's on that interface, static or advertised; `none` without one, the field absent in
  JSON) and the DNS servers in use
  (`resolvectl`), and what sets them: `network set`'s override (`set by     \`<short>-stow
  network set\`:` and its settings — `DHCP` or the address via its gateway, then the IPv6
  address via its gateway, `automatic IPv6` or `no IPv6`, then the DNS servers), the network
  `vm create` gave (its cloud-config's file; with its settings, which the cloud-config also
  records in `/etc/<name>/install-network.yaml`, rewritten at every boot — a record that does not
  read is logged, once per error, and left out), or DHCP (a VM whose cloud-config wrote none).
  Then a `role` line for each of the release's secondary NICs (`role       <role>: <MAC>
  <addresses, or no address>; set by …` — `no NIC is named so` when the VM names none — set by
  `` `<short>-stow network set --role <role>`: `` and the override's settings, or by `the
  cloud-config or \`network attach\``), an `unnamed` line for each NIC no role names, which the
  cloud-config leaves unaddressed (`unnamed    <kernel name> <MAC>: <its global addresses, or no
  address — one an earlier file or lease gave it shows>, as no role names it; \`sudo
  <short>-stow network attach --role <role> --mac <MAC>\` names it` — a physical NIC (no
  virtual link, no NIC enslaved to another link, its master's) with a kernel's name whose MAC
  neither the seed nor `network attach` claims: a role's NIC whose rename
  failed or awaits its reboot is its role's line; none on a VM whose seed names no NIC role,
  while the primary role's NIC is not named (the boot removed the file, and DHCP configures those
  NICs), or when the links or the claims do not read, logged), and the change awaiting confirmation, a secondary's named with its role
  (`roles`, `unnamed` — each NIC's `name`, `mac` and `addresses` — and `pending.role` in `--json`).
- `network attach` (as root; then add the NIC on the VM's platform and restart the VM, or
  `sudo <short>-stow reboot` when the NIC is there already, in either order:
  [vm-create's](vm-create.md#creating-the-vm-with-opentofu)) names and addresses a NIC the VM's
  cloud-config does not name, for a secondary role of the release's `host.interfaces` (`kind:
  nic`), from the next boot: by its `--mac` (a unicast MAC), with `--mode` `dhcp`, `static` with
  `--address` (IPv4 with its prefix) or `none` (the default: the link up, no address), as `vm
  create --interface` addresses a secondary. It records the NIC in `<dir>/interfaces.yaml`
  (`role`, `mac`, `driver`, `mode`, `address`) and
  writes `/oem/96_<name>-interfaces.yaml`, a cloud-config every boot runs after the seed's: its
  `/etc/systemd/network/09-<name>-<role>.link` (09- sorts before the seed's 10- files) in the
  initramfs stage, before udev names the NICs, and its `10-<name>-<role>.network` at boot. The
  `.link` matches the NIC by two lines, `MACAddress=<mac>` and `Driver=<value>`, the value the
  same rule as the first boot's pin ([vm-create's](vm-create.md) "The NICs"), from the driver
  recorded as `driver`: the NIC's own driver as udev records it (`ID_NET_DRIVER` in
  `/run/udev/data/n<ifindex>`), read when the NIC is there at the attach (a NIC of a device with
  that MAC, not enslaved):
  - a driver of an accelerated networking's virtual function (`mlx4_en`, `mlx5_core`, `mana`: a
    physical NIC of one, a Mellanox NIC on metal): `Driver=<driver>`, so that NIC is named;
  - any other driver, or none (the NIC not there yet, attached before the platform adds it, or
    udev recording no driver of it): `Driver=!mlx4_en mlx5_core mana`, which leaves the virtual
    functions out (Azure's, enslaved to `hv_netvsc`, of its MAC), and still matches the NIC after
    a change of its model keeping its MAC. The limit: a physical NIC of one of those drivers
    attached before it is there is not named until `network attach` is run again, same flags,
    once the NIC is there (and `sudo <short>-stow reboot`): that run records its driver. Run again
    for the same role and MAC while its NIC is not there, the driver recorded is kept; another
    MAC drops it.

  Several NICs of that MAC there (a virtual function beside its NIC before the NIC enslaves it),
  the one whose driver is not a virtual function's is the NIC; with no such one alone, the
  attach is refused: `--mac <mac>: the VM's NICs <nic> (<driver>), … all have it, and no one alone
  is told apart from a virtual function's (mlx4_en, mlx5_core, mana): which one is the NIC is not
  known` (fix `give each NIC its own MAC on the VM's platform, then run this again`; a NIC udev
  records no driver of is named `(no driver udev records)`). One attach runs at a time: it holds
  `<dir>/interfaces.lock` while it reads `<dir>/interfaces.yaml` and writes it and the
  cloud-config, so two at once each keep the other's NIC.

  The release's MTU and routing drop-ins apply to its `.network` file. A NIC the seed named by its original name alone (one NIC role, its MAC
  not given) had the seed's `.link` file replaced by one matching its MAC and driver by the VM's boot
  ([vm-create's](vm-create.md) "The NICs"), so the new NIC never takes its name, whichever
  order the NIC and the attach come in. It prints `<role>: the NIC <mac> is named and addressed
  (<mode>) from the next boot: ` and what is left: `the NIC is there: `sudo <short>-stow reboot`
  names it` (a NIC of a device has that MAC), `add the NIC on the VM's platform, then restart the
  VM: the boot names it` (none has; a NIC another enslaves, a virtual function of that MAC, is
  none), followed, when no driver is recorded, by `; its driver unread (no NIC there, or none
  udev records), its link leaves out a virtual function's drivers (mlx4_en, mlx5_core, mana): a
  NIC of one of them is named once this is run again with the NIC there`; the VM's NICs, or the
  NIC's `ifindex`, unread, it is refused with the error, before anything is written (a NIC gone between the listing of the VM's NICs and the read of its MAC or `ifindex` is none). Given again for a role, it replaces the role's MAC
  and addressing (applied at the next boot, with no window: `network set --role` re-addresses
  with one, and its override outranks this addressing). Refused: a role that is not one of the release's
  NICs, the primary (`network set` addresses it), a role the cloud-config names (its `.link` file
  there; one whose presence does not read refused with the error, its fix ``restore it as the
  VM's cloud-config writes it (`sudo <short>-stow reboot` writes it again), then run this
  again``), a role while the cloud-config names one by its NIC's original name, not pinned to
  its MAC (a VM seeded before 0.40.0, or one whose first boot did not pin it: a NIC added may take
  that name; ``--role <role>: the VM's cloud-config names <pinned role> by its NIC's original
  name, not pinned to its MAC: a NIC added may take its name``, a refusal, fix ``pin it first: by
  hand, as "A VM seeded before 0.40.0" in docs/vm.md says, or, on a VM seeded by Stowage 0.40.0
  or later, leave its NIC the VM's only one and restart the VM, whose boot pins it to that NIC's
  MAC; then run this again``), a MAC another
  recorded NIC has, that the cloud-config or its first boot's pin names another NIC by, or that a
  NIC named as another role has, `--address` without `static` or `static` without an IPv4 one, a
  mode other than the three, and a run not as root. The
  install's warning about a role no NIC is named for counts these NICs once a boot named them (a
  NIC recorded and never attached names none: the warning stays, saying so). A
  `<dir>/interfaces.yaml` of Stowage 0.39.0 or earlier holding an entry with `pin: true` (that
  release's `network attach` pinned the seed's NIC so) is refused, by `network attach` and by
  `network set --role` and the install's warning that read it: ``<dir>/interfaces.yaml has a pin
  entry from Stowage 0.39.0 or earlier: remove its entries with `pin: true` (the first boot pins
  the NIC itself now), then run this again; this VM's cloud-config, from before 0.40.0, does not:
  pin its NIC by hand first, as "A VM seeded before 0.40.0" in docs/vm.md says`` (fix ``pin the
  VM's NIC by hand ("A VM seeded before 0.40.0" in docs/vm.md), remove the entries with `pin:
  true` from <dir>/interfaces.yaml, then run this again``); one that does not decode otherwise
  (strictly read) is refused the same way, naming the file and the decoder's error (fix `fix
  <dir>/interfaces.yaml (a list of role, mac, driver, mode and address), or remove it and run
  `network attach` again for each NIC it held`). `network set --role` of a role no NIC is named
  for, whose hint reads that file, answers either refusal 409 as the role's (`role <role>: no NIC is named so on this VM: <refusal>`), its fix kept, and changes nothing.

  **A VM seeded before 0.40.0** has no pin: its seed names its only NIC by its original name, so
  a NIC added later may take the role's name, and `network attach` does not pin it (it refuses
  the primary). Before adding a NIC to it, pin that NIC by hand, as root on the VM, `<role>` its
  role (the NIC's name, `ip link`) and `<name>` the project's name:

  ```sh
  mac=$(cat /sys/class/net/<role>/address)
  drv=$(udevadm info -q property -p /sys/class/net/<role> | sed -n 's/^ID_NET_DRIVER=//p')
  case "$drv" in mlx4_en|mlx5_core|mana) ;; *) drv='!mlx4_en mlx5_core mana';; esac
  cat > /oem/96_<name>-<role>-pinned.yaml <<EOF
  #cloud-config
  stages:
    initramfs:
      - name: "<name>: the interface <role> pinned to its NIC's MAC"
        files:
          - path: /etc/systemd/network/10-<name>-<role>.link
            permissions: 420
            content: |
              [Match]
              MACAddress=$mac
              Driver=$drv

              [Link]
              Name=<role>
  EOF
  sync /oem/96_<name>-<role>-pinned.yaml
  ```

  The `Driver=` line follows the pin's rule: the NIC's own driver when it is a virtual
  function's (a physical NIC of one), else the virtual functions' drivers left out. Every boot
  from the next one writes the role's `.link` file by that MAC and driver after the seed's step (`96_` runs after `95_userdata`), so no NIC added later takes the role's name. Then
  remove the `pin: true` entries of `<dir>/interfaces.yaml`, if any, and attach the NIC: the next
  `network attach` writes `/oem/96_<name>-interfaces.yaml` without that release's pin, which the
  one above replaces.
- `network set` sets an override that outranks the cloud-config's network, as a whole (a setting
  left out is not kept from before): `--mode static` with
  `--address` (IPv4 with its prefix, 1 to 32) and an optional `--gateway`, or `--mode dhcp`
  (DHCPv4); `--ipv6` turns IPv6 on, in either mode — without it the link has no IPv6
  (`LinkLocalAddressing=no`, `IPv6AcceptRA=no`, and `DHCP=ipv4` with dhcp). With it, networkd
  takes the router advertisements (SLAAC and the IPv6 default route) and, with dhcp
  (`DHCP=yes`), DHCPv6, its client started at once rather than on a router advertisement's
  managed flag (`[DHCPv6] WithoutRA=solicit`): the clouds (AWS, Azure, Google Cloud) give the
  address by DHCPv6. With IPv6 on (here or from `vm create --ipv6`), Stowage keeps the primary
  link soliciting the routers while it has no IPv6 default route — networkd stops its router
  solicitations at the first advertisement of any router, a router lifetime of 0 (a router that is
  not a default one) included, so one lost answer of the default router would leave the link
  without a default route until that router's next unsolicited advertisement:
  `<name>-route6.service` (`<short>-stow route6-boot`), once the network is online and before
  Docker starts, waits up to 60 s for the IPv6 default route, sending a router solicitation on the
  primary link at 1 s, then 2, 4, … s apart, and past the 60 s warns in its journal (`warning: no
  IPv6 default route on <link> after 1m0s: the services start without one; …`, or `warning: the
  routes did not read for 1m0s (…)` when `ip` failed throughout) and lets the boot
  go on; the host daemon then keeps soliciting, every 1 s doubling to an hour (RFC 7559), while
  the route is missing (the route checked at each solicitation and every 30 s, whether it is there or not; a failed read of the routes is logged
  once and neither starts nor ends a stretch; IPv6 turned off ends one, its warning cleared), and a minute without one is a warning in
  `status` (`network    warning: no IPv6 default route on <link> since <time>: …`,
  `"network_warning"` in JSON) and one `network.no_ipv6_route` event for the stretch; the
  warning clears once a route is back (logged). A link given a static `--address6` without a
  `--gateway6` expects no IPv6 router: the boot does not wait for its IPv6 default route, the
  daemon does not solicit one, and `status` gives no warning of its absence (networkd's own
  solicitations are as ever). Also with it,
  `--address6` (a static IPv6 address with its prefix, 1 to 128, beside the advertised ones)
  and an optional `--gateway6` (link-local, such as `fe80::1`, or in the address's subnet; /127
  and /128 reach any gateway on the link); `--dns` (at most 4, IPv4 or IPv6, duplicates dropped) in either mode, and with `dhcp` in place of
  the lease's; given in either mode, they replace DHCPv6's and the router advertisements' too. Refused before anything changes: another mode, an address or gateway with `dhcp`,
  no address with `static`, `--address6`, `--gateway6` or an IPv6 `--dns` server without
  `--ipv6`, an address with a zone, a loopback, link-local, multicast,
  unspecified or 240.0.0.0/4 address, an IPv6 `--address` or `--gateway`, an `--address6` that is
  not IPv6 (an IPv4-mapped one included), loopback, link-local or multicast, or up to /126 its
  subnet's anycast address (all zeros after the prefix), a `--gateway6` without `--address6`, not
  IPv6, with a zone, multicast, outside the subnet up to /126 (unless link-local) or equal to the
  address, up to /30 the subnet's network
  or broadcast address or a gateway outside the subnet (/31 and /32 reach their gateway on the
  link: networkd is given an on-link route to it), a gateway equal to the address, and a change while another awaits confirmation or once
  a reboot is scheduled. The override is recorded in `/usr/local/<name>/network.yaml` (0600, on
  the persistent partition, strictly read), rendered as
  `/etc/systemd/network/01-<name>-override.network` (`Name=en* eth*`; sorted first, so networkd
  takes it), then `networkctl reload` and `networkctl reconfigure` of the interface (the one `network`
  shows); with static
  addresses, each address (an IPv6 one past duplicate address detection: one another host has
  never does) and the default routes via the gateways must reach that interface within 10 s, whatever other link
  holds a preferred default route. A change that fails is undone at once and reported (the settings before it rendered and
  applied again).
- An addressing change (mode, `--ipv6`, an address or a gateway, IPv4 or IPv6; any change from no override) awaits
  confirmation: unless `network confirm` keeps it within `--revert-secs` (default 90, 30 to
  3600; a confirmation that comes once the window's timer fired is refused, 409, and the change
  undone, the refusal naming what ended it (`the change's window ended: …`, `a revert was asked:
  …`, `the change could not be applied: …`, `the host daemon restarted inside the window: …`, or
  `the change is being undone (<why>): …`) — while the undo at the window's end failed and is tried again, or gave up, too, the
  confirmation trying it again; `network confirm` with nothing awaiting confirmation fails, saying that a change not
  confirmed in time is undone; either refusal ends with the settings in force, `in force: network:
  <the primary's>; <role>: <a secondary's>`; as is one past the deadline with no undo armed, one
  the daemon's stop cut), the settings before it come back, on the interface the change
  was applied on (recorded with it, wherever the default route moved since) — at the window's end, when the host daemon restarts
  inside it (no network request runs before that; a record the daemon stopped before applying is
  applied then, and tried again as a revert is while it fails), and at a reboot inside it (`<name>-network.service` runs `<short>-stow network-boot`
  before networkd starts, rendering the override and undoing a change never confirmed). A
  DNS change alone, or `--no-revert`, applies with no window. `network revert` undoes the change
  awaiting confirmation now (refused when none does). A state file that does not read (unknown
  key, invalid setting) sets nothing at boot, fails `network` and `network set` naming the file,
  and `network reset` drops it, with no window. The file carries `version: 2` when IPv6 is off or a static IPv6
  address is set — in the override, or in the settings a change awaiting confirmation would bring
  back; without a version (IPv6 on everywhere, no static IPv6 address — the form a release older
  than `--ipv6` writes and reads) it is read with IPv6 on, and one holding an `ipv6`, `address6`
  or `gateway6` key, or a version other than 2, does not read. A release older than `--ipv6` reads an
  override with the version as such a file: after `rollback` to it, the
  whole override (its IPv4 addressing too) is dropped at boot and the cloud-config's network
  comes back — before rolling back to it, `network set --ipv6` without `--address6`, then `network confirm`
  (the settings before a change awaiting confirmation count too), whose record it reads. A revert that fails is tried again every
  15 s, 5 times in all; a later change of the same NIC stops it.
- `network reset` drops the override, back to the cloud-config's static address or DHCP, on the
  same window (the override comes back unless confirmed); with no override it changes nothing.
- `network set --role ROLE` sets a secondary NIC's override, on the release's secondary NIC
  (`host.interfaces`, `kind: nic`, not `primary`) of that role, which the VM names (by its
  cloud-config, `vm create --interface`, or `network attach` once a boot named it), whatever set
  its addressing before: `--mode dhcp` (DHCPv4, never its gateway, routes, DNS servers or the
  host name), `static` with `--address` (IPv4 with its prefix, checked as the primary's) or
  `none` (the link up, no address) — as a whole, never a gateway, IPv6 or DNS servers, which are
  the primary's. It is recorded in `/usr/local/<name>/network-<role>.yaml` (0600, strictly read,
  `version: 2`) and rendered as `/run/systemd/network/09-<name>-<role>-override.network`
  (`Name=<role>`; it sorts before the cloud-config's and `network attach`'s `10-` file, and the
  release's MTU and routing drop-ins apply to it; under `/run`, a release older than `--role`
  renders none: after `rollback` to one, the cloud-config's or `network attach`'s settings
  apply, and the record is kept for a later release), then `networkctl reload` and `networkctl
  reconfigure <role>`; a static address must reach the link within 10 s. It follows the
  primary's rules otherwise: the window (`--revert-secs`, `--no-revert`, `network confirm`,
  `network revert`, undone at the window's end, at the daemon's start and at a reboot inside
  it), a change that fails undone at once, and `network reset --role ROLE` back to the settings
  the cloud-config or `network attach` gave the role. One change awaits confirmation at a time,
  across the primary and the secondaries. Refused before anything changes: the primary's role
  (`network set` without `--role`), a role that is not one of the release's secondary NICs, a
  role no NIC is named for on the VM (409, a refusal, exit 3, on every case: `role <role>: no NIC
  is named so on this VM: <case>`, its fix `<what names it>, then set its network`; below, each
  as `<case>: <what names it>`, the install's warning's words, by what names the role): the
  cloud-config by a MAC no NIC has,
  ``the VM's cloud-config names it by its MAC (<mac>): add the NIC of that MAC on the VM's
  platform (or fix the MAC of the one there) and restart the VM`` — `network attach` refuses such
  a role; by a MAC one NIC has, ``…, and its NIC is here: `sudo <short>-stow reboot` names it``;
  by a MAC several NICs have, ``…, and <n> NICs of this VM have that MAC, so the boot names none
  of them: remove the other NICs with that MAC on the VM's platform (or give each a MAC of its
  own) and restart the VM``; the boot's pin (its `.link` file matching a MAC and a `Driver=`), its NIC gone, ``the
  VM's boot pinned it to its NIC's MAC (<mac>, Driver=<value>), and no NIC of that MAC is on this
  VM: leave one NIC on the VM that no other role names (remove the others on its platform[ but
  the NICs `network attach` recorded, which keep their roles: <role>'s <mac>, …]) and restart
  the VM, which pins the role to that NIC``, or there of a driver the pin does not match, ``…,
  and the NIC of that MAC here has the driver <driver>, which the pin does not match: <the same
  fix>``, or there and matched, ``…, and its NIC is here: `sudo <short>-stow reboot` names it``;
  its NIC here (by the seed's MAC or the pin) while another device holds the role's name, ``…,
  and its NIC is here, but another device holds the name <role> (MAC <mac>, or no MAC): remove or
  rename that device (or remove the record that names it so: its .link or .netdev file), then
  `sudo <short>-stow reboot` names it``;
  a `.link` file naming neither a MAC nor an original name (empty, cut short or foreign), ``its
  .link file <path> names no NIC (neither a MACAddress= nor an OriginalName=): restore <path> as
  the VM's cloud-config writes it: `sudo <short>-stow reboot` writes it again``; `network attach` recorded it and its NIC is there, its link matching the NIC's driver
  as written (`Driver=` as above, matched as udev matches it), ``its NIC (<mac>) is recorded and
  there, and is named so from the next boot: `sudo <short>-stow reboot```, or, a boot since the attach
  having written that link and not named the NIC, ``its NIC (<mac>) is recorded and there, and a
  boot since the attach did not name it so (its link: <path>): `udevadm test-builtin net_setup_link
  /sys/class/net/<its name now>` tells the .link file that names it instead: remove that file, then
  `sudo <short>-stow reboot```, or `…, but another device holds the name <role>` with its fix as
  above; there, its link not
  matching it (a physical NIC of a virtual function's driver attached before it was there),
  ``its NIC (<mac>) is recorded and there, but its link matches Driver=<value> (the driver
  recorded: <driver, or none>), not the NIC's (<its drivers, or none udev records>): `sudo
  <short>-stow network attach --role <role> --mac <mac> --mode <mode>[ --address <address>]`,
  run with the NIC there, records its driver, then `sudo <short>-stow reboot` names it``; recorded and not
  there, `its NIC (<mac>) is recorded, and not on this VM yet: add it on the VM's platform with
  that MAC and restart the VM`; nothing, ``none is recorded for it: `sudo <short>-stow network
  attach --role <role> --mac <its MAC>` records one, named from the next boot: add that NIC on
  the VM's platform and restart the VM``; the cloud-config by its original name, never pinned,
  ``the VM's cloud-config names it by its original name, as the VM's only NIC: leave its NIC
  alone on the VM (remove the others on its platform[ but the NICs `network attach` recorded,
  which keep their roles: <role>'s <mac>, …]) and restart the VM, which names it (and,
  for a VM seeded by Stowage 0.40.0 or later, pins it to that NIC's MAC, so NICs added after it
  keep their names)``; a file the case reads that does not read (a `.link` file, `network
  attach`'s record, the kernel's or udev's NIC records), a refusal (exit 3), `role <role>: no NIC
  is named so on this VM: what names one is not known (<error>)`, as the install's warning says
  it, its fix `restore what does not read (<error>), then set its network`), the primary's change
  while the cloud-config's network file or `.link` files do not read (409, a refusal: `the
  network override's NIC: …`, its fix `restore the file that does not read (<error>), or the VM's
  cloud-config that writes it, then set the network`: which NIC it matches is not known, never
  every NIC; at boot, `network-boot` then leaves the override file an earlier boot
  rendered as it is, neither dropped nor matching every NIC, logs `the network override: <error>:
  its file is left as an earlier boot rendered it` and the console banner says `network:
  <settings>; set with `<short>-stow network set`; which NIC it matches does not read (<error>):
  its file is left as an earlier boot rendered it`; `network` keeps the override as its source;
  with a change awaiting confirmation there, that change's file goes instead, at boot (logged
  `the network override: <error>: the change never confirmed is undone, its file removed: the
  cloud-config's settings apply`), at its window's end, at the daemon's start and on `network
  revert` (logged `the network override: <error>: the change is undone, its file removed: the
  cloud-config's settings apply`), as the settings before it cannot be rendered: the record holds
  them, `network` does not name the override as its source, and the banner says `network:
  <settings> recorded, not in force; set with `<short>-stow network set`; which NIC it matches
  does not read (<error>): its file is removed, the cloud-config's settings apply`; the daemon's
  start leaves a file the boot left as it is), a gateway, IPv6 or DNS
  server, an address without `static`, `static` without one, and another mode. Each NIC's revert
  (at its window's end, or tried again while it fails) is its own: another NIC's change leaves
  it armed, and the same NIC's change replaces it. A change awaiting confirmation names
  its NIC (`<role>'s network change awaits confirmation`). A record that does not read, the
  primary's or a secondary's, sets nothing at boot and stops every change, `network confirm`
  and `network revert` (it may hold the change awaiting confirmation), each naming the `network
  reset [--role ROLE]` that drops it, which goes ahead whatever another NIC does (with no window,
  another NIC's revert kept); `network` shows a secondary's on its role's line (`as its
  override's record does not read: <why>`; `error` in `--json`). A record of a role the
  release no longer names is kept and not read.
- **Several uplinks** (`host.uplinks`, [spec](spec.md)): `uplinks` shows each way out, in the order
  declared, the primary last when it is none of them (`(last resort)`), with its state — `online`
  (it reaches the check), `no-internet` (up, but it does not), `up` (the last resort, which is not
  checked), `connecting`, `down` (no cable or no address), `off` (another is forced), `absent` (no
  NIC is named so, or no radio is there), `unnamed` (a modem is connected by a device that is not its role's: see
  below) —, whether it is metered, and its addresses; then the one in use. The IPv4
  default routes' metrics rank them: 100, 200, … by position, 20000 more for one that does not
  reach the check, 30000 for the last resort; an uplink's own subnet ranks with it, so two on the
  same network do not take each other's traffic. NetworkManager checks its uplinks every 30 s; the
  host daemon checks a primary listed in the order itself, through its link alone, by the same
  rule: two failed checks in a row, 5 s apart, put it after the uplinks that work, two good ones
  give its place back, each logged, its address kept. A NIC that loses its cable is left at once. A
  connection open through an uplink that is left is cut: the VM's own, and those it forwards,
  which are masqueraded, start again by the next one.
  - The primary may be unplugged: a boot waits 15 s for its network, then starts the stack as soon as
    any uplink has an address (without one, after systemd's 2 minutes). With IPv6 on, which is the
    primary's alone, the boot also waits a minute for its IPv6 route.
  - DNS follows the uplink in use within seconds, the VM's and the containers', which ask the VM's own
    resolver: the daemon has it ask that uplink's servers, unless a VPN's link takes every name, as
    Tailscale's DNS does. The VM's own name is the network's servers' to answer.
  - A VM made by an early release may not record its primary's network: that primary is not ranked
    (the log says so, and it stays after the uplinks that work or, with a static address, before
    them), and `prefer` and `force` are refused, until `network set` gives it one.
  - `uplinks auto` (the default) follows the order; `uplinks prefer ROLE` puts ROLE first while it
    reaches the check (metric 50), then the others; `uplinks force ROLE` uses ROLE alone, **even
    while it reaches nothing**, until `uplinks auto` or `prefer`: every other wired uplink is
    disconnected, and a default route to nowhere (metric 25000) keeps traffic off the primary, whose
    address stays and answers on its own link. Force an uplink only with another way in: a client
    beyond the primary's link no longer gets an answer through it. ROLE is one of the order (400
    otherwise). The mode applies at once, with no window to confirm it in, and is kept across
    reboots and upgrades in `/usr/local/<name>/uplinks.yaml` (no file: `auto`); one that cannot be
    applied leaves the mode before it (500, `…: the uplinks run in <mode> again`), and
    `prefer` and `force` are refused (409) while a network change of the primary awaits confirmation. A record that does
    not read, or names a role the running release has no uplink for, is `auto`, said in the log, and
    kept.
  - **A metered uplink in use** (NetworkManager's word, which takes it from the network: a phone's
    hotspot says so) makes the large transfers wait. `upgrade`, its dry run too, and `backup run` to
    a destination are refused before anything is transferred (409, exit 3: `the uplink in use, lte,
    is metered: the upgrade waits for one that is not`), and `--metered` (the operator's alone, the
    app socket answers 403) runs them all the same. The scheduled backup waits instead: `status` and
    `uplinks` say so (`"backup_waits": true`, the mark `/usr/local/<name>/backup-waits`), and it runs
    once an uplink that is not metered is in use. Backups kept on the host (`keep_local`) and
    `backup run --output` never wait, nor does a boot, which pulls the images its release needs. A
    state that cannot be read makes nothing wait (logged).
  - While an uplink is in use, what the VM answers to a client beyond the primary's link leaves by
    the uplink: reach the VM from its own LAN, or over a VPN it runs. IPv6 is the primary's alone,
    whatever the mode.
  - `network set --role` refuses an uplink, and a port of a bridge (400): an uplink's addressing is NetworkManager's. The stack's
    networks keep the primary's MTU, whichever uplink is in use.
  - The daemon's API: `GET /v1/uplinks`; `POST /v1/uplinks` with `{"mode": "auto"|"prefer"|"force",
    "role": …}` (both sockets); 409 on a release without `host.uplinks`.
- **A radio among the uplinks** (`kind: wifi`, the machine's Wi-Fi as a client; `kind: wwan`, its
  cellular modem). Install the machine over a cable, which may go once the stack's service has
  connected the radio: the VM then boots and runs by the radio, and the primary comes back with its
  cable. Its driver is `host.modules`' to load only when the kernel does not find it by itself, and its firmware
  `linux-firmware`'s, which the bundle has.
  - The service `host.uplinks.app` names drives NetworkManager over the system bus, so it holds the
    networks and their secrets, and stores them: what it adds in memory (`save no`,
    `AddConnection2` with the flag `in-memory`) goes with a reboot, as does what it saves, `/etc`
    being the image's, so it adds its connections again at each start. A Wi-Fi one names the role's
    interface (`interface-name`), a modem's none (NetworkManager knows a modem by its control port,
    such as `cdc-wdm0`). Give each `ipv6.method=disabled`: an uplink carries IPv4 alone, and an IPv6 route by a
    radio is ranked by no mode.
  - The bus refuses a uid the host has no user of: the OS bundle makes the user `stowage-radio` with
    the one declared. Polkit lets it add, change, delete, connect and disconnect connections, scan,
    and turn the radios on and off, and refuses it NetworkManager's other actions (its
    configuration, the host's name, all networking off). It cannot take the primary or any NIC that is no uplink,
    which NetworkManager is told to leave alone, whatever is asked of it. It can change or delete the
    connection of a wired uplink too, until the next boot: give the service no more than the radios' job.
  - A radio's rank is the order's and the mode's, whatever metric its connection has: the daemon puts
    it back within seconds. `force` of another uplink leaves a radio connected, behind the default
    route to nowhere (metric 26000 and more), so the service may scan and connect meanwhile; `uplinks` shows it `off`.
  - Nothing is open on a radio unless something names it: SSH open to every source, the front and the
    routes without `interfaces` leave it out. `front.interfaces` or a route's `interfaces` naming the
    role opens them there; SSH is open there to the sources `--ssh-allow` or `ssh-allow set`
    gave, which are accepted on every interface (`ssh-allow` shows the image's rule as every source).
  - A machine has one radio of each kind: of two, the first found takes the role's name; a second Wi-Fi
    stays unused, and a second modem, if the service connects it, is ranked and closed as the first. A modem is the role's when its traffic goes by the network device the kernel gives it
    (QMI and MBIM do, without multiplexing); one that dials (`ppp0`), multiplexes (`qmimux0`) or is a PCIe one speaking QMI (`mhi_hwip0`) is
    shown `unnamed`: it is ranked and metered as the role, closed as it is, but the firewall masquerades nothing by it and
    opens nothing there. With a `wwan` role, what names no interface is closed on every link a modem may
    make, `ppp*` and `ww*` among them, a VPN's too; `lint` refuses a NIC or tun role of such a name there.
  - A boot waits for no radio: 15 s after networkd, with no cable in any wired NIC, the stack starts,
    and its service connects the radio then. With a cable in that gives no address, the boot waits
    systemd's 2 minutes.
- **A LAN behind the VM** (`kind: bridge`, [spec](spec.md)): the VM joins its member NICs (its ports) into
  one network, of which it is the router, the DHCP server (with `dhcp`) and the DNS server. IPv4 alone.
  - `lan` shows each: its address, its ports (`up`: something is plugged; `down`; `absent`: no NIC is
    named so), its DHCP pool (`none` without one), the addresses kept for given clients, and the clients that hold
    an address (address, MAC, the name the client gave itself, until when). `status` has a line of it
    (`lan        lan 192.168.77.1/24; 2 DHCP client(s)`), and `lans` in `--json`. `lan --json` is `{"lans": [{"role",
    "addresses", "dhcp_pool", "ports": [{"role", "state"}], "reservations": [{"mac", "address"}],
    "leases": [{"address", "mac", "hostname", "expires"}], "clash", "error"}]}`.
  - The operator changes it, in place of the release's settings: `network set --role lan --mode static` with
    `--address`, `--dhcp-pool` (the first and the last address) or `--dhcp-reserve MAC=ADDRESS` (repeated, at most
    256; an address kept may be outside the pool). What is not given stays as it is; a pool or an
    address kept that the new subnet does not hold is refused, naming the flag. `--dhcp-reserve none`
    drops every address kept. A new address waits for `network confirm` as any addressing change; a pool or
    an address kept applies at once. `network reset --role lan` goes back to the release's. When a later
    release gives the LAN a DHCP server, an address you set before stays: the release's pool is used
    where that address's subnet holds it, else the LAN has none until you give one (`--dhcp-pool`). A client
    takes a change when it renews its lease or is plugged again.
  - The stack's app reads the LAN (`GET /v1/lan`, both sockets; 409 on a release without a bridge) and
    changes nothing of it: `POST /v1/network`, its `confirm`, `revert` and `reset` answer 403 on its
    socket for a bridge's role.
  - Its clients reach one another, the VM, and what the role's `forward` names: with the uplinks there
    (`forward: [wan, lte]`) they go out by the one in use, under its address. An open connection is cut
    when the uplink changes, and the next one leaves by the new one. With a VPN's role there, and the
    bridge in that role's `forward`, both sides reach each other. Out of any
    NIC `forward` names, the primary or a secondary, they take its address (masqueraded, IPv4).
  - On the bridge, the firewall opens DHCP (UDP 67) and DNS; SSH, the front and the routes without
    `interfaces` are open there as on any NIC. DNS is the VM's own resolver, which asks the servers of
    the way out in use; an L4 route on port 53 (`l4.routes`, on
    every address, the bridge's or its role) answers the clients in its place, for its protocol: its service
    binds the bridge's address, not every one, as the VM's resolver holds 53 on its own. A LAN moved
    (`network set --role lan --address`) has another: restart that service once it binds the new one (it may
    bind the interface `lan` in place of an address), or the clients' names go unanswered. The clients the
    route's `allow_input` leaves out ask the VM's resolver.
  - Leases and addresses outlive a reboot (networkd's table, `/usr/local/networkd`): `lan` lists the
    clients of before once something is plugged into a port, when the DHCP server starts. The LAN keeps its
    address with nothing plugged, and no boot waits for it.
  - A network of the VM's own that overlaps the LAN's (an uplink's, a hotel's Wi-Fi say) is reported,
    in `lan`, `status` (`clash` in JSON) and the daemon's log, with the command that moves the LAN. The LAN never moves
    by itself: its clients hold its addresses.
- **A VPN the stack runs on the VM's only NIC** (Tailscale, for one): no `uplinks` are needed. Declare
  the NIC and the VPN's device, and forward one to the other: `interfaces: { wan: { primary: true,
  reason: … }, ts: { kind: tun, device: tailscale0, forward: [wan], reason: … } }`. What the VPN's
  clients send out leaves by `wan`; its masquerade is the VPN's own, or the service's `nftables`
  table. The routing rules and routes a service adds itself (Tailscale's rules 5210 to 5270 and its
  table 52) stay through a `network set` and a restart of the VM's network service
  (`/usr/lib/systemd/networkd.conf.d/50-<name>.conf`).
- `ssh-allow` shows the sources SSH accepts (each a CIDR; `0.0.0.0/0, ::/0` is every source),
  what set them (`set by     ssh-allow set`, `the cloud-config (vm create --ssh-allow)`, or `the
  image` (`0.0.0.0/0, ::/0`; with no rule file, `sources    none: <file> is absent: no rule lets SSH in`, `[]` in JSON); `"from": "set" | "cloud-config" | "image" | "unknown"` in JSON), and a change awaiting
  confirmation (`pending    awaits confirmation for <n> s more, else back to <sources>`; `"pending":
  {"previous", "deadline", "secs_left"}`). A rule file holding other lines than SSH's sources is
  shown as `sources    unknown: <why>` (`"rules"` in JSON). `--json` prints the daemon's answer
  (`message`, `sources`, `from`, `rules`, `pending`) on every verb.
- `ssh-allow set CIDR[,CIDR…]…` (sources repeated or comma-separated, each with its prefix, as
  `vm create --ssh-allow` takes them; masked and deduplicated, an IPv4-mapped one as its IPv4
  network) replaces the sources SSH accepts,
  whatever set them before: the daemon records them in `<dir>/ssh-allow.yaml` (root's, 0600),
  writes `/etc/nftables.d/ssh.nft` (`ip saddr <cidr> tcp dport 22 accept`, `ip6 saddr` for IPv6)
  and loads the firewall again (`nft -f /etc/nftables.conf`: Docker's rules stay). `/etc/nftables.d`
  is not kept across boots: at every boot the cloud-config's SSH step (`vm create --ssh-allow`)
  writes the seed's sources, or the image's rule stays, and then `<name>-ssh.service` (run only
  while the record exists, after the cloud-config's boot stage and the firewall's load, before the
  host daemon: `<short>-stow ssh-boot`) writes the recorded sources over them and loads the firewall again — the seed's sources
  are the first boot's alone, on an OS built by Stowage 0.50.0 or later, whatever release made the seed. A change still awaiting
  confirmation at that boot is undone there: to the sources recorded before it, written for this
  boot, or, with none recorded before it, its record dropped and this boot's rule file left; a record that does not read fails the unit
  (`systemctl --failed` names it), the seed's sources (or the image's rule) left. At every start,
  the daemon writes the rule file from the record again when it differs (once; a failure is
  logged, and `ssh-allow` shows the difference). Every load of the firewall Stowage's own processes make (`ssh-allow`'s,
  `ssh-boot`'s, an install's start writing its ports) holds one lock,
  `/run/nftables.d/.firewall.lock`, from its files' writes to its load's end, so no load commits
  an older view of the files over a newer one; the boot's own loads (`nftables.service`, the
  cloud-config's step) come before the units that write after them. The change comes undone unless `ssh-allow confirm` keeps it within
  its window (`--revert-secs N`, 30 to 3600, default 90; every change of SSH's sources has one:
  another value is refused, 400, `revert_secs <N>: every change of SSH's sources has a window, 30
  to 3600 s`): run
  the confirmation over a **new** SSH connection — not one shared with the session that ran `set`
  (OpenSSH's `ControlMaster`/`ControlPersist` reuse it: `ssh -S none` opens a new one) —, which
  proves the new sources let you in — the
  session that ran `set` stays open either way (the firewall accepts an established connection).
  At the window's end, at the daemon's start and at a reboot inside it, the rule file before the
  change comes back, and the sources before it (none recorded before: the record goes, and the
  cloud-config's step applies again at the next boot). A change that fails to load is undone at
  once (500, `…: the sources before it are back`). `ssh-allow revert` undoes the change awaiting
  confirmation now. `set` reads the session's `SSH_CONNECTION` (an administrator of the `admin`
  group reaches the daemon without `sudo`, which drops it; without it the check is not made): when
  it comes from an address none of the new sources holds, it warns `this session comes from
  <address>, which none of the new sources holds: …` once the change is applied. The firewall's
  lock is waited for 15 s at most by the daemon: a change that cannot take it fails, the sources
  before it staying (500, `the firewall's lock: …: the sources before it are back`). The window counts from the change's load. A change that could not be applied,
  whose restore is tried again (or gave up), is restored first by the next `set`; while that
  restore fails, `set` is refused (409, exit 3: `an earlier change that could not be applied is
  still being restored: …`, its fix: wait, or fix what fails). Nothing tells a new
  connection from the one that ran `set`: a confirmation proves the new sources only when run over
  a new one. While a change is being undone (its window ended, a revert was asked, or its load failed:
  its undo under way, tried again, or given up), or awaits confirmation past its deadline with no
  undo armed (one the daemon's stop cut, which its start does), `ssh-allow` shows `pending    <what
  ended it>: the change is being undone (or its undo is tried again); a confirmation comes too late
  …` (`"ended": true`, `"ended_by"`: `the change's window ended`, `a revert was asked`, `the
  change could not be applied`, `the host daemon restarted inside the window`, or `the change is
  being undone (<why>)` for another undo the daemon logged), and `confirm` is refused naming it (`<what ended it>: the sources
  before it are back`), trying the undo again. An undo writes the sources recorded before the change, or, with none recorded, the rule
  file before it (or none). A record
  the rule file does not match (a load that failed, a boot's unit that did not run) shows what the
  file holds, with a `warning    …` line (`"rules"`): `<file> does not hold the recorded sources (<list>): \`<short>-stow ssh-allow set
  <list>\` writes them again`, or while a change awaits confirmation, `\`<short>-stow ssh-allow revert\` undoes the change awaiting confirmation` (`"rules"`); an empty rule file shows `sources    none: <file> holds no
  rule: …`; one holding other lines than SSH's sources (edited by hand) `sources    unknown: …` and
  `set by     unknown (a rule file edited by hand)` (`"from": "unknown"`); a rule file `ssh-allow set` wrote whose record is gone shows `set by     ssh-allow
  set` with `warning    <record> is gone: the cloud-config's sources (or the image's rule) come back
  at the next boot; …`; a change from a rule file of other lines than SSH's shows `else back to
  the rule file before it (…)`, and one from no rule file removes the one it wrote when undone;
  a change whose load fails leaves the firewall as it was (`nft -f` is atomic), its rule file
  written back and the sources before it recorded at once; a change from no source shows `else back to no source`. Refused before anything changes (400, a refusal, exit 3): no source
  (`sources: none given: SSH would accept no source, …`), a source without its prefix (`sources:
  "<value>" is not a source with its prefix (192.0.2.0/24, 2001:db8::/32)`), a window out of range;
  409: a change already awaiting confirmation (`ssh-allow confirm` or `revert` first), a reboot
  scheduled; `confirm` or `revert` with nothing awaiting. The verbs ask the daemon (`GET /v1/ssh-allow`;
  `POST /v1/ssh-allow` with `{"sources": […], "revert_secs": N}`, `POST /v1/ssh-allow/confirm`,
  `POST /v1/ssh-allow/revert`); the app socket reads the sources but never changes them (403). To change the sources of a VM you reach
  from an address that is about to change, set the new and the old together, confirm from the
  new, then set the new alone: an operator already shut out reaches the VM through its platform's
  console only.
- The console's login screen (`/etc/issue.d`, after the host name and `IPv4: <address>`) tells
  what sets the network (`network: <the override's settings, as \`network\` prints them>; set
  with \`<short>-stow network set\``; else "the VM's cloud-config (DHCP, or its static
  address)"), each secondary NIC's override (`<role>: <its settings>; set with \`<short>-stow
  network set --role <role>\``) and, while a change awaits confirmation, when it goes back
  (`06-<name>-network.issue`, written at boot and at each change, then `agetty --reload`); the
  cloud-config adds the connect line and, on a VM whose seed names its NICs by role while its
  primary is named, `NICs no role names carry no address: \`<short>-stow network\` lists any by
  its MAC`.
- Disk pressure (`hooks.maintenance.disk_pressure`; the VM only): the daemon reads the use of the
  persistent partition (the filesystem of `/usr/local`, which holds the install and Docker's
  volumes: used of used and available, as `df` counts it, the blocks reserved for root in
  neither) as it starts and every 10 minutes — 1 minute after a check that could not read the
  disk, or whose POST was not sent for want of the install or the service's address (at boot the
  daemon starts before the stack is up), got no answer, or was answered 5xx, for 10 such checks in
  a row; past them (a service whose address never comes, a broken compose file) every 10 minutes
  again, until a check that does not ask sooner. At
  `soft_pct` or past it — `soft`, or `hard` at `hard_pct` or past it — it POSTs
  `{"level": "soft", "used_pct": 80.3, "soft_pct": 75, "hard_pct": 90}` (`application/json`;
  `used_pct` rounded down to a tenth) to `post`, at the service's address on the stack's network
  with `<service>:<port>` as the `Host` (no proxy, no redirect followed; 30 s for the lookup and
  the request), with `Authorization: Bearer <value>` when
  `auth_secret` names a secret; below `soft_pct` it sends nothing. It sends nothing either before
  the first install, while the service has no container (the stack down, an upgrade), or when the
  install has no value for `auth_secret`. Each POST is logged to the daemon's journal (`journalctl -u <name>-hostd`), never the token. What to
  do about it (purge, shorter retention) is the service's. `status` prints `pressure   <level>:
  <used>% used (soft <soft_pct>%, hard <hard_pct>%)`, the use read now (`unknown: the disk cannot
  be read` when it cannot), and the last POST (its time, level and use, and the answer's status —
  with the first 512 bytes of a non-2xx answer, unprintable characters as spaces, when no
  `auth_secret` is set: with one, the status alone, as an answer may echo the token — or why none
  was sent, the token shown as `<auth_secret>` should an error quote it); `status --json` gives them as `disk_pressure`, beside `disk` (`total_bytes`,
  `available_bytes`, `used_bytes`). Past `hard_pct`, the
  console's login screen says so (`08-<name>-disk.issue`, then `agetty --reload`, run again by
  the next check when it failed), until a check finds the use below it or cannot read the disk; a
  release without the hook removes that banner as the daemon starts.
- A `volumes-age-rclone` backup (a project without a database) is a `pg-age-rclone` one without
  the dump: each of its `volumes` is archived as below, then a manifest — `{"project", "release":
  {"version", "revision"}, "volumes"}`, JSON, encrypted to the same recipients — is uploaded as
  the backup's last object, in the dump's place (the volumes are read live, as below: the whole
  backup is then that live read, which suits what the stack writes once or rarely — a CA's key,
  a VPN node's identity, an operator's edits — and a file changing as it is read fails the
  backup; files written together, such as a CA's index and serial, may be archived between two
  writes):
  `<destination>/<name>-volumes-<UTC time>-<version>-r<revision>.manifest.age`, each archive
  `<the same name, .manifest.age left out>.<volume>.tar.age`. `backup list` lists the manifests
  (and a `pg-age-rclone` project's dumps), retention and the archives' pruning go by them as by
  the dumps, and its settings' one profile is `volumes`. `restore` of one decrypts the manifest
  first, before anything stops, and refuses (409, before the job: an object ending in
  `.pgdump.age`, `… is not a volumes-age-rclone backup, which <name> takes: its backups end in
  .manifest.age`, or of a profile other than `volumes`, `… a volumes-age-rclone backup's profile is
  volumes`; then, in the job: `… is not a backup's manifest`, `… is the manifest of
  the volumes V of P R, not of the volumes …`, or the identity that does not decrypt it: `nothing
  restored`) a manifest that is not exactly one JSON object of this project, this release and the
  release's volumes in their order (64 KiB at most); it then stops every service (there is no
  database to keep up), stages and swaps the volumes in as below — no database is loaded or
  swapped, the volumes are the whole backup, so `.stowage-volumes-split` marks the install from
  the first volume's swap — and brings the stack up and provisions it. A machine made again with
  `--secrets` awaits it as it awaits a dump.
- No backup is taken while an install made again by `--secrets` awaits its data (`status`'s `awaiting
  its data`): the timer's run and `backup run` are refused naming the way on (the timer's unit
  fails, so the wait is seen), and an upgrade takes no backup first — a backup then would store an
  empty machine beside the old one's backups.
- While an install made again by `--secrets` awaits its data, in the `acme` or `dns-cloudflare`
  TLS mode, its front waits too: the stack starts without it (`docker compose up … --scale
  stowage-front=0`: its volumes made and readied, no container), which the start says (`the front
  waits for the install's data: the restore puts the front's certificates back before it starts,
  so it asks its ACME CA for none it had`), so it asks its ACME CA for nothing before `restore`
  puts the certificates of the backup back (below); the front routes are not served until then.
  The restore that ends the wait starts it with the stack; `provision` ending the wait starts it
  (`starting the front, which waited for the install's data`), as does `reset-db`, the front then
  asking its CA for its certificates. A held front's start ends `<name> <version> is running; the
  front waits for the restore, which brings its certificates back: its routes are not served until
  then`, with no URL. When `provision` ends the wait and the front's start then fails, it fails
  naming the way on (`the wait for the install's data ended, but starting the front, which waited
  for it, failed: … (\`<installer re-run>\` starts the stack, the front with it)`): the wait is
  over, so a later `provision` does not start it. A wait marker `provision` cannot remove while the
  front is held fails it (`<marker> could not be removed: the front, which waits for the install's
  data, stays stopped; remove it, then \`<installer re-run>\` starts the stack, the front with
  it`); with no front held, it is only logged. While the front is held, `status`, the service
  watch and its `service_down` events leave it out, with no container (by design) or a stopped one;
  a front container started by hand that runs is listed (the hold bypassed).
- The front's certificates (the `acme` and `dns-cloudflare` TLS modes): every backup, of either
  provider, takes the front's ACME account and the certificates it was issued — the `caddy/acme/`
  and `caddy/certificates/` directories of its data volume, `stowage-front-data` (not its locks,
  nor its OCSP staples, fetched again, nor `caddy/pki/`, the `internal` mode's local CA, which
  `secrets export` carries) — archived as a volume is, after the volumes and before the dump or
  manifest, as `<the same name>.stowage-front-data.tar.age` (a front that holds neither yet, or
  whose volume was never made, archives as empty). Its digest is recorded as every object's, and
  retention, the archives' pruning, `backup export`, `backup run --output` and `restore --input`
  take it as a volume's archive (a project's volume never has that name: lint keeps names
  starting `stowage-` for Stowage). In another mode no such archive is taken, and a restore puts
  nothing back. A `restore` into an install made again that awaits its data (its front waiting,
  above) checks it with the backup's other objects before anything stops — its digest or seal, or, with
  `--unrecorded`, `the archive is unpacked unchecked into the front's volume: the ACME account and
  certificates it holds are the ones the front serves with` — then, still before anything stops,
  removes a front container there (one started by hand) and puts it in the front's volume: each
  of `caddy/acme/` and `caddy/certificates/` it holds replaces the volume's, given to the volume's
  owner (the front's user), through a staging directory of its own (`.stowage-restore-front`);
  a failure there restores nothing, the front still waiting. Once the restore is done the front
  starts, serving those certificates and asking its CA only for one missing or due for renewal. A
  backup without that archive (taken in another mode, or by a Stowage before 0.50.0) restores,
  its log saying `<object> holds no archive of the front's certificates (<where>): the front asks
  its CA for them`; a front volume not there gets nothing (`the front's volume is not there: …`).
  A restore into an install that does not await its data leaves its front's ACME state as it is:
  a front that has run holds its own, newer than any backup's.
- Rehearsing a recovery: a restore onto a throwaway machine (a VM or a Docker install made again
  from the export and a backup) should run its install with `--acme-ca` pointing at a staging
  ACME directory (Let's Encrypt's: `--acme-ca
  https://acme-staging-v02.api.letsencrypt.org/directory`): its front then asks the staging CA,
  which keeps the certificates it issues apart from the production CA's (Caddy keeps each CA's
  under its own name), so a rehearsal never spends the production CA's allowance of 5 duplicate
  certificates a week, which the real recovery needs; the backup's certificates put back are the
  production CA's, which that front does not serve.
- Backups (a `pg-age-rclone` or `volumes-age-rclone` `backup`): the daemon runs `pg_dump --format=custom --compress=9`
  (owners and privileges kept: the stack's roles exist on every install) as `database.roles.migrate` inside the database service (`docker
  compose exec`: the server's own version), encrypts the dump with age as it streams, to every
  recipient of the settings (any one's private key decrypts it; the VM holds none), and pipes it to
  the backup runner — rclone 1.76.1, preloaded, run with `docker run --rm --pull never --network host
  --cap-drop ALL --cap-add DAC_OVERRIDE --cap-add DAC_READ_SEARCH --security-opt
  no-new-privileges:true` (those alone: it reads and writes its configuration, whoever owns it —
  root on the VM, the operator running a Docker install's backup; the runner's shell, which archives and restores volumes, keeps
  `CHOWN`, `DAC_OVERRIDE`, `DAC_READ_SEARCH`, `FOWNER`, `FSETID` and `MKNOD` alone, for files of
  every owner, their modes, set-id bits and device nodes)
  (it reaches the destination, and names it, as the VM does — over IPv6 too), the settings' rclone config mounted from a directory under `/run/<name>/`
  (root's, removed afterwards; one a killed run left is removed by the next run once over 70
  minutes old, and every one as the daemon starts; on Docker, a read's under the install's
  `.read/`, a job's under its `.host-*` directory, never the system's temporary one) — which uploads it with `rclone rcat` to
  `<destination>/<name>-<profile>-<UTC time, 20261010T030000Z>-<version>-r<revision>.pgdump.age`;
  nothing is written to the VM's disk. Before the dump, each of the backup's `volumes` is
  archived the same way beside it, as `<the same name>.<volume>.tar.age`: a tar of the volume's
  files (owners and modes kept), read while the stack runs by the runner's own `tar`, the volume
  mounted read-only and the container on no network, a restore's `.stowage-restore` and
  `.stowage-replaced` left out
  (Docker's volume of the compose project, found by Compose's labels, else by the name Compose
  gives it when it carries no other project's labels — another project's is refused; one never
  created archives as empty). A volume's files are read live, unlike the dump's snapshot (a file changing as it is
  read fails the backup, which says so): the volumes suit what a
  stack writes once or rarely (minted keys and certificates, a service's own state between
  writes). The dump is the backup's last object: a backup that fails deletes every object it
  sent, and `backup list` lists the dumps alone. Bytes are the whole backup's. A profile listing tables keeps the data of those tables
  only (every table's schema is kept: the other tables' data is excluded with
  `--exclude-table-data`, quoted, so names are taken literally); a listed name no table has is
  logged. A profile `{ exclude: [pattern, …] }` keeps every table, leaving out the rows of the
  tables its patterns match (`--exclude-table-data=<pattern>`, pg_dump's own matching: `*` and
  `?` wildcards, `schema.table` or a table in any schema; their structure kept). The backup then fails unless the destination holds an object of exactly the bytes
  sent. A backup that fails — the size check included — deletes the object its upload may have
  left (a deletion that fails, other than for an object not there, is logged), and says what
  failed: the dump, the upload, the hour's limit, or the daemon stopping. The daemon's stop waits
  up to 5 min 45 s for a running backup to clean up and record its failure
  (`<name>-hostd.service`'s `TimeoutStopSec` is 7 min); each runner's container is named
  `<name>-backup-<random>` and removed when its run is cut off (the hour's limit, the daemon's
  stop); an upload's runner is stopped gracefully first — `docker stop --time 20`: SIGTERM, then
  20 s for rclone to abort a multipart upload, whose parts would otherwise stay in the
  destination. After a backup,
  the profile's backups (its file names) older than `retention_days` are deleted (`rclone delete
  --min-age`), then — whatever the retention — the profile's volume archives and seals whose dump is gone (retention goes by the
  dump's age; one younger than two hours may be a backup's still running, another install's in a
  shared destination, and stays); a profile the release no longer declares is never pruned: its
  backups stay, and `backup list` marks them, until `backup remove` deletes them (below). A
  pruning that fails is logged and recorded, the backup stands. A backup takes at
  most an hour. `backup run` is a job (`<short>-stow` prints its log as it runs; refused until
  `<name>.service` ran, during another job, and once a reboot is scheduled); its last run —
  object, profile, release, start and end, bytes, error, pruning error — is kept in
  `/usr/local/<name>/backup-last.json`, which `backup status` shows with the timer's next run.
  Once a backup's last object is uploaded and its size checked, the SHA-256 of each of its
  objects, as uploaded, is recorded in `/usr/local/<name>/backup-digests.json` (0600; by the
  object's path in its destination, so the same name in another destination has no record; the
  newest 4096 objects are kept, within 2 MiB, the oldest dropped first), which `restore` checks; a backup whose digests cannot be
  recorded fails and its objects are deleted (a file there that is not one names itself: remove
  it: a restore of a backup it recorded then goes by the backup's seal).
- A backup's seal: each backup stores one more object, after its dump (or manifest),
  `<the same name>.seal.age`, encrypted as the others are: the SHA-256 of what each of the
  backup's objects holds, authenticated (HMAC-SHA-384) under the install's backup key,
  `STOWAGE_BACKUP_KEY`, a secret each install of a release that runs backups generates (an
  upgrade from a release without it too), recorded with its other secrets in `.env`, given to no
  service and never answered by the app's socket. `secrets export` carries it, so a machine made
  again from the export (`--secrets`) restores the old machine's backups without `--unrecorded`
  (`<object> is proven by its seal, made under this install's backup key` in the job's log): keep
  an export taken after the key was generated, the upgrade that brought it included. A restore
  reads the seal of a backup the install recorded no digest of. An object that differs from what
  the seal says is refused as one that differs from its record is, and one the seal does not
  name is refused (`<object> is no part of the backup: its seal (…) does not name it`), whatever
  the flags. A front's archive the backup had (its record or its seal says so) and the store no
  longer holds is warned of in the job's log (`warning: … is gone, and the backup had it`): the
  restore goes on without it. Without `--unrecorded`, an identity that does not open the seal is
  refused before anything stops (`is the identity one of the backup's recipients?`), and so is a
  seal the destination does not give (`the backup's seal, …, does not read: …`). Where the seal proves nothing, the refusal says why — `the backup has no seal (…)`
  (one taken by a release built with Stowage 0.73.1 or earlier), `its seal (…) was not made under
  this install's backup key: another install took it, or the seal was changed`, `its seal (…)
  does not open (…)`, `its seal (…) does not decrypt whole (…)`, `this
  install has no backup key to read a seal with` — and `--unrecorded` loads the backup unchecked.
  A backup encrypted again for other keys under the same names stays proven. The seal does not prove
  that a backup is the newest: its name says when it was taken, as `backup list` and the
  question of `restore OBJECT` do (`…, taken 2026-12-19 03:00 UTC`). Whoever holds the key can
  make a seal: it is guarded as the export is. A seal that cannot be stored fails the backup; a
  backup taken without a key has none, its log saying so. It is never listed as a backup, and goes
  with its backup: retention, `keep_local`, the pruning of what a failed backup left.
- The backup settings are the operator's, in `/usr/local/<name>/backup.yaml` (0600, on the
  persistent partition, strictly read; none: no backup runs), set over SSH with `backup config`
  (the cloud-config carries none): `destination` (`remote:path`, the remote a section of the
  rclone config — a remote name is letters, digits, `_`, `.`, `+`, `@`, `-` and spaces, at most
  64; at most 1024 bytes, no control character; refused when it writes to the runner's own disk,
  which goes with its container after each run, or to its memory: a `type = local` or
  `type = memory` remote (or `:local:`, `:memory:` on the fly), a bare path, or a remote
  leading to one through a wrapper's `remote` (alias, crypt, chunker, compress, hasher…) or a
  union's or combine's `upstreams` — `the remote R writes to …: … give a destination reachable
  from outside the host's containers (SFTP, S3, …)`, at `backup config`, `backup verify` and every
  read of the settings), `rclone_config` (the rclone config file's text,
  at most 32 KiB: the destination's credentials; `-` reads it from standard input; never shown —
  `backup config` and its JSON say only that it is set), `recipients` (1 to 16 age public keys,
  `age1…`, X25519 or post-quantum `age1pq1…`, at most 2048 bytes each, one per flag, never
  both in one list: refused when
  given, naming the classic keys to replace; given, they replace the list. A list holding no post-quantum key is warned about on standard error, never refused (`warning: … encrypted to classic age keys alone (age1…): a copy taken today opens to a quantum computer later; give post-quantum keys instead (age-keygen -pq makes one, age1pq1…)`) — by `backup config` and `backup status`
  each time they show them, and in the log of every backup encrypted to such a list (`warning:
  this backup is encrypted to classic age keys alone …`: the run's output, the timer's journal),
  `backup run --output`'s own `--recipient`s among them. To move to
  post-quantum keys: `age-keygen -pq`, then `backup config --recipient age1pq1…`; the archives
  written before stay readable with the old identity, so keep it, and give `restore` both
  identities in one file, which reads an archive of either kind), `retention_days`
  (default 30; 0 keeps every backup; at most 3650), `schedule` (a systemd calendar event, checked
  with `systemd-analyze calendar`, without `%` or `\`; default `*-*-* 03:00:00 UTC`), `profile`
  (one of the release's, default its `default_profile`) and `keep_local` (`--keep-local N`, 1 to
  100: no destination, the backups kept on the host, below; given, it drops the destination and
  the rclone config, and a destination given drops it; with a destination or an rclone config
  beside it, refused: `keep_local keeps the backups on the host, without a destination: drop the
  destination and its rclone config, or keep_local`; `retention_days` is a destination's). A change gives the flags given and keeps
  the rest; the first needs a destination and the rclone config (or `keep_local`) and a recipient; `--remove` drops the
  settings. A value it cannot take, or a schedule `systemd-analyze` rejects, is refused (exit 3),
  nothing saved; a `systemd-analyze` that cannot run fails it (exit 1). `<name>-backup.timer` (`RandomizedDelaySec` 15 min, `Persistent`: a run missed while
  the VM was off runs once the timer starts again) is never enabled: the daemon starts it once
  settings exist, at each change and as it starts, on their schedule — one other than the default
  is the runtime drop-in `/run/systemd/system/<name>-backup.timer.d/schedule.conf`, then
  `systemctl daemon-reload` and a restart of the timer —, and stops it when they are removed (on a
  host without that unit, nothing); no boot runs it on a schedule not the operator's. Settings this release cannot read still start it,
  so its runs fail and say why; on the default schedule when the file does not decode, or when
  its schedule is one the unit cannot hold or `systemd-analyze` refuses (the daemon's log says so;
  `backup config` still shows the stored one); a `systemd-analyze` that cannot judge it (it did
  not run, a signal cut it, it failed otherwise) keeps the stored one, logged as unchecked. As the
  timer is `Persistent`, a restart whose schedule had a time pass since the last scheduled run (a
  new schedule, settings set again) runs a backup at once. The timer starts `<name>-backup.service`, which
  runs `<short>-stow backup run --if-configured` (nothing, saying why, without settings, before the
  install, or for a release without a `pg-age-rclone` backup or an OS without the runner; while
  another job runs — a `backup verify`, a restore, an upgrade — it waits for that job to end, at
  most 10 minutes, then runs at once, reading its settings, the install and its secrets then (a
  change made during the wait counts; settings removed skip it), or fails as refused (409) when the job still runs; a reboot
  scheduled, and any other refusal, fails it at once; at most 75 minutes). A run that fails is
  tried again 15 minutes later (`Restart=on-failure`), at most 6 starts in 3 hours
  (`StartLimitIntervalSec=3h`, `StartLimitBurst=6`), as on a Docker install. `backup run` asked by
  hand is refused at once (409) while a job runs. `backup list` lists the destination's backups of
  the project — `<name>-<letters and digits>-<UTC time>-…`, a profile a later release dropped
  included and marked `a profile the release dropped: never pruned`, another project's in a
  shared destination not — (name, size, time), and those kept on the host, whatever the settings
  (none: those alone; `no backup in the destination or on the host`), marked `local: kept on the
  host (backup export)` (`"local": true` in JSON); `backup verify` writes `<destination>/<name>-verify.txt` (again each time)
  and reads its size back. Given `--destination`, `--rclone-config` or `--recipient`, it tries
  those over the saved settings (or, with none saved, as the whole settings; checked as `backup
  config` checks a change) and saves nothing; the answer says the settings were proposed. It is a
  job (`backup-verify`, its target the destination, one at a time with the others), which the
  verb follows and waits for: done, it prints that the destination is reachable and writable;
  failed, it fails with the destination's reason; with `keep_local` settings it is refused (409,
  `the backups are kept on the host (keep_local): there is no destination to verify`). A release whose spec has no `pg-age-rclone` backup refuses every
  `backup` verb (409), but the timer's run. `backup status` and `backup config` count what the host
  keeps (`kept_on_host` in JSON, its `bytes` with the volumes' archives); under settings that keep
  none there, or with none set, no setting prunes it, and they say so (`on the host  N kept by
  earlier settings, SIZE: never pruned (…)`): `backup remove` deletes each. `backup status` shows a backup running, the one an
  `upgrade` takes first included.
- `backup remove OBJECT` deletes one backup `backup list` names — of a profile the release dropped,
  kept on the host by settings changed since, or any other — for good: its dump (or manifest), its
  volumes' archives, its seal and its records in `backup-digests.json`. It is taken from the host
  when `backups/` there holds anything of it, else from the settings' destination, as `restore`
  reads it (one in another destination needs that destination's settings, or its own tools; the one
  `backup run --output` left there to stream goes at the next, and is refused here: see below). It
  prints the backup, where it goes from and each object with its size, then asks, on the terminal
  (`--accessible`: a plain line); `--yes` (`-y`) removes without asking, and with neither a terminal
  nor `--yes` it is refused. `--dry-run` runs every check, prints what goes and removes nothing.
  `--json` prints one object instead, once done (or under `--dry-run`): `{"object", "where",
  "local", "objects": [{"name", "size"}], "bytes", "last", "recorded", "removed"}` (`local` left
  out for the destination's; the job's log on standard error).
  - The dump goes first, so a removal cut anywhere (the connection, the daemon, the host) leaves
    nothing `backup list` shows or `restore` takes; then the archives and the seal; the records
    last. The same command again finds what is left and finishes: it prints `left       no backup any
    more: what a removal or a backup cut off left of it`, or `left       its recorded digests alone`.
    A dump that cannot be deleted fails the removal with nothing else removed; another object that
    cannot fails it once the rest went, each named. A removal takes at most an hour, each object in a
    destination at most a minute.
  - Refused (exit 3, nothing removed): a name that is no backup of the project (400, `"<object>" is not a
    backup of <name>`); one found neither on the host nor in the destination (404, `<object> is not in
    …`); the last backup, or one the destination cannot be read to tell of (below), unless
    `--last`, which removes it all the same, with `warning: no other backup of <name> that replaces it
    is known to be left`; one `backup run --output` took that is still on the host (its recorded
    digests prove it until the next `backup run --output` removes it); while another job runs (a backup, a restore, an upgrade; on Docker it waits for a backup or
    restore of the install to end) or a reboot is scheduled; one kept on the host while an export
    streams; archives in a destination with no dump, less than two hours old and never recorded by
    this install (another install's backup may be running); and what goes having changed since it
    was shown. A destination that cannot be read fails it (exit 1) when the host does not hold the
    backup.
  - A backup is the last unless another, on the host or in the settings' destination, is one this
    install restores for certain: its digest recorded by this install (a seal beside it is not enough:
    another install's backup in a shared destination has one), taken from the release the install runs
    and of a profile that keeps every row (`all`, without exclusions). So `--last` is also asked for the
    backup of an earlier release until one of the running release is taken, and always by a project
    with no such profile. The listing and the records alone are read: not whether the other's archives
    are all there and whole, nor its digest still right, nor whether you hold the identity that opens it
    — `restore` checks those. Restore from a backup before you remove the one it replaces, when that
    matters.
  - A copy exported earlier (`backup export`) of a backup kept on the host restores, once this removed
    its recorded digests, by its seal alone, or with `--unrecorded`: said before it asks (`warning: a copy of it exported …`).
  - A backup this install did not record is removed with `warning: this install has no record of
    taking it: another install sharing the destination may have`.
  - It is a job, `backup-remove`, its target the object; the app socket is refused it (403). `backup
    status` still shows a backup removed as the last one run, when it was: that is the run's record.
- On a release with `host.uplinks`, `upgrade` and a backup to a destination wait while the uplink in
  use is metered, unless `--metered` (see "Several uplinks" above).
- `upgrade` takes a backup first, in its job, when settings exist (`--skip-backup`: none) with the
  settings' profile — kept on the host with `keep_local` settings, where it stays until pulled;
  a backup that fails is logged and the upgrade goes on (the boot still dumps
  the database to `snapshots/` before it migrates, encrypted to the same recipients).
- Backups kept on the host, and pulled over SSH: a tool that reaches the VM over SSH pulls each
  backup into a store of its own (through its own credentials) and gives one back to restore,
  while the VM holds no credential to any storage.
  - `backup config --keep-local N --recipient age1…` (no destination): the scheduled backups and
    an upgrade's first one are written to `/usr/local/<name>/backups/` (root's, 0700, on the
    persistent partition, whose disk the stack's data shares: it must hold them), each object
    0600, named as in a destination, written as `<object>.partial` and renamed once whole (what a
    backup cut off left goes at the next backup kept there and as the daemon starts). A write on
    the host leaves a twentieth of that disk free: a backup finding less, or reaching it as it
    writes (read every 64 MiB), fails (`the disk of <dir> has N bytes available, and … would leave
    it less than the M kept free for the stack's data (free space or grow the disk)`), what it
    wrote removed. `keep_local` is the operator's: the app socket is refused it (403), as it drops
    the destination and the rclone config. After each
    backup, the profile's N latest (by the time their names give) are kept and the others
    deleted with their volumes' archives; an archive whose backup is gone goes once two hours
    past its time. While an export streams (it holds `backups/.export.lock` shared), the pruning
    is skipped, never waited for: the backup stands, its pruning error says `a backup kept on the
    host is streaming out (backup export): the next backup prunes them`. Each object's digest is recorded as `local:<object>` (`backup-digests.json`).
    `restore OBJECT` reads one kept there first, then the destination.
  - `backup export OBJECT -o FILE|-` streams a backup kept there out as one archive (below), to
    FILE or standard output, then says so on standard error as `backup run --output` does (a
    client that takes no write for 10 minutes ends it, cut short); one not kept is refused (exit 3, 404, `<object> is not among the backups kept on the host (\`backup
    list\` marks them local), nor one streamed out still there`).
  - `backup run --output FILE|-` takes a backup now, as a scheduled one does (`--profile`, else
    the settings', else the release's default), with or without settings, encrypted to the
    `--recipient` keys given (repeatable, 1 to 16; they replace the settings'), else the
    settings' recipients, else refused (exit 3, `no recipient to encrypt the backup to: give one or
    more (recipients, --recipient age1…), or set them with \`<short>-stow backup config
    --recipient\``); `--recipient` or `--json` without `--output` is refused, and through the
    API `output` with `if_configured`, or `recipients` without `output` (400, `recipients are a
    backup streamed out's (output): the others are encrypted to the settings'`); the operator's
    socket alone (403 from the app's). It is a `backup` job (its log on standard error), held in
    `/usr/local/<name>/backups/.output/<the backup's name>/` — kept until the next one's job sweeps
    it, or the daemon starts (while any export streams, nothing is swept: that job fails at once,
    `a backup is streaming out now (backup export): back up again once it is done`), never listed nor pruned, nor recorded as the last backup `backup status`
    shows —, then streamed (`GET /v1/backup/export?object=O&output=1`; one swept meanwhile is
    refused, 404, `the backup <object> taken to be streamed out is gone (another was taken since,
    or the host daemon restarted): back up again`) to FILE (`FILE.partial`, 0600, made before the
    backup is taken, so a file that cannot be written fails at once, `--output: …`, a FILE that is
    a directory is refused, `--output: <FILE> is a directory: name a file`, and one that
    exists — another run's, or one cut off — is refused, `--output: <FILE.partial> exists: another
    run writes it, or one cut off left it; remove it, or write elsewhere`; renamed once whole,
    removed otherwise) or standard output, which holds the archive alone.
    Standard error ends with `<short>-stow: <object> streamed to <FILE | standard output> (<bytes>
    bytes, sha256 <hex>)`, or under `--json` with one JSON line, `{"object", "sha256", "bytes",
    "release": {"version", "revision"}}` (the archive's SHA-256 and size as written; the release
    its name gives). Its digests are recorded, so this install restores it given back without
    `--unrecorded`. A stream that stops (a read of the backup failing, the connection) fails the
    command (exit 1, `streaming <object> out stopped after N bytes: …; the backup stays on the host
    until the next backup run --output, or the host daemon's restart: \`<short>-stow backup export
    <object> -o FILE\` streams it out again`; a FILE that cannot be written once the stream is
    whole, `writing FILE: …`, the same), its `FILE.partial` removed: the daemon cuts its answer short, never ending it as
    whole. `backup export OBJECT` streams a backup kept there, else one streamed out still there.
  - The archive is a tar (ustar; PAX for a name over 100 bytes) of the backup's objects as stored,
    encrypted: the seal (`….seal.age`) first, then the volumes' archives, in the release's order, then the front's archive when
    the backup took one (`….stowage-front-data.tar.age`, the `acme` and `dns-cloudflare` modes),
    the dump (or the manifest) last; each 0600, owned by 0:0, timed as its name says, so the same backup always exports the
    same bytes. `tar -t` lists it, and each object extracts and decrypts with `age -d` as a
    destination's does: each object is binary age, not armored (the secrets export is armored).
  - `restore --input FILE` also loads a dump an upgrade took (`/usr/local/<name>/snapshots/`), the
    database alone: "The dumps an upgrade takes" in [installer](installer.md). `--input -` reads one
    as it reads an archive.
  - `restore --input FILE|- --identity FILE` restores such an archive, confirmed as `restore
    OBJECT` is (`--input -`: standard input is the archive, so an identity file and `--yes` are
    required, refused before anything is sent; `restore OBJECT` and `--input` together, or
    neither, or an empty `--input`, are refused). The daemon (`POST /v1/restore/input`, the operator's socket alone:
    the request's JSON on one line, without `object`, which is the archive's — given, refused, 400,
    `object is the archive's: give none` —, and, for a dump, an optional `name`, its file's base
    name when it is one an upgrade gives (another is refused, 400), told from the record of the dump
    of that name, never used as a path; then the archive) checks the request as for `restore
    OBJECT`, refuses it while a job runs before it reads the archive,
    then reads the archive into `/usr/local/<name>/.stowage-restore-input/` (root's alone; one
    such restore at a time, 409 `another restore of an archive given is running`; removed as the
    restore ends, after a refusal, and as the daemon starts) and refuses it (exit 3, `the archive:
    …: nothing restored`) unless it is exactly one backup of this project taken from the release
    the install runs (its first object names it, refused as `restore OBJECT` refuses an object),
    its objects in order, each a regular file the disk has room for (leaving it the twentieth
    above), and nothing after its end but
    zeros: an empty one, one cut short (`it ends before <object>: it is cut short`, `<object> is
    cut short`), one holding another object or one more. The restore is then `restore OBJECT`'s,
    reading the objects where they are, their digests checked against `local:<object>`, else
    against the archive's seal: an archive this install, or the one whose secrets it was made
    with, streamed out restores as it is, another install's only with `--unrecorded`.
- One job runs at a time; none starts once a reboot or a shutdown is scheduled, and neither is
  scheduled during a job.
- The event journal: the host daemon and the health gate append what happened to
  `/usr/local/<name>/events.jsonl` (root's, 0600; one JSON object per line), which survives the
  daemon's restarts and reboots; `/usr/local/<name>/.stowage-events` is the writers' lock and holds
  the last number given, the last one a rotation dropped and the last boot recorded. Every entry is `{"seq", "at", "kind", …}`: `seq` is one past the last
  entry written in the journal's life (never reused; a crash may skip one), `at` the time
  (RFC 3339, nanoseconds, UTC). Past 2000 entries the journal keeps its last 1000. The kinds and
  their fields (a field without a value is left out):
  - `job.started` — `job` (the job's `started`, as `GET job` answers it: its identity),
    `job_kind` (`upgrade`, `rollback`, `reset-db`, `backup`, `backup-verify`, `backup-remove`, `restore`,
    `rotate`), `target`, `boot_id` (the boot it started in; absent when its id was not read).
  - `job.ended` — `job`, `job_kind`, `target`, `state` (`done` or `failed`), `error` (failed),
    `result` (done: what the job found, `GET job`'s `result` — `backup-verify`'s and `backup-remove`'s message),
    `reboot` (`{"action", "drain_secs"}`: the reboot the job scheduled as its last step — an
    upgrade's, `{"action": "reboot", "drain_secs": 30}`, a rollback's, `{"action": "reboot",
    "drain_secs": 5}`; absent when it scheduled none). A job that reboots at its end journals its
    `reboot.scheduled` and its `job.ended` (done) in one append, in that order, so a long poll
    answers both or neither; both are written before the job's `state` reads `done` in `GET job`,
    and before the reboot runs, so a shutdown that stops the daemon never leaves that job without
    an end. When the reboot then fails, the end stands (the job stays `done`) and a
    `reboot.cancelled` with the job's `by` tells it.
  - `job.lost` — `job`, `job_kind`, `target`, `reason`: `the daemon restarted` (its
    `job.started` was written in this boot), `the system rebooted` (in another), or `the daemon
    restarted, or the system rebooted (a boot id was not read)` (its `boot_id` or this boot's was
    not read: only two ids read tell two boots apart); written by a starting daemon for each
    `job.started` the journal holds without an end.
  - `reboot.scheduled` — `action` (`reboot` or `poweroff`), `drain_secs`, `by` (the `job` that
    scheduled it: an upgrade's reboot, a rollback's; absent when asked for), `boot_id` (the
    daemon does not start when the kernel's boot id does not read: `the kernel's boot id
    (/proc/sys/kernel/random/boot_id) does not read: the host daemon tells boots apart by it`). A `job.started` and a `reboot.scheduled` carry the id of the very
    `boot.started` record their append writes with, never one read apart from it.
  - `reboot.cancelled` — `action`, `reason`: `systemctl <action> failed: …` (with `by`, the
    `job` whose reboot it was, when a job scheduled it; a rollback's goes on to say whether the
    boot assessment was put back, see `rollback`), or `the daemon restarted before it`
    (written by a starting daemon that finds the last `reboot.scheduled` without a cancel,
    scheduled in this same boot — both ids read and equal; a `reboot.scheduled` without one is
    left open).
  - `boot.started` — `boot_id`, `release` (`{"version", "revision"}`: the release of the
    writer, the OS's), `slot` (as `status`'s `boot`: `active`, `passive`, `recovery`, also while it resets the disk, or `live`; absent off Kairos),
    `fallback`; once per boot id, before any other entry of that boot: whichever writer appends
    first in a boot (the daemon as it starts, the health gate's verdict, the first install's
    end) writes it before its own entries — a starting daemon's `job.lost` and
    `reboot.cancelled` for what the boot before left open come after it, whichever process wrote
    first — when the last boot recorded — kept in
    `.stowage-events`, so through a rotation — is another. A boot whose id cannot be read is not
    recorded; a writer that could not read it (the daemon, the health gate) reads it again at its
    first entry a minute or more after the failed read (never at every entry), and keeps it once
    read.
  - `boot.judged` — the health gate's verdict, at each judgement: `boot_id`, `release`,
    `on_trial`, `verdict` and `reason` (why the install was not healthy, or why marking a boot
    good failed). `verdict` is `healthy`; `went_back` (on trial, unhealthy: the gate reboots and
    Kairos boots the passive system — also when marking the boot good or kept failed, as the next
    boot falls back); or `kept_unhealthy`, with `kept` telling why the system keeps running:
    going back is refused (the dry rollback's refusal), there is no passive system, or the boot
    is not on trial; or `not_installed`, on a boot that held no install when the gate ran (a
    first install given over SSH after it): nothing was judged (`went_back`, `on_trial`, when
    the gate then failed to mark the OS a first boot switched to good). `reboots` says whether the gate reboots now: `true` only on a `went_back`
    that reboots into the passive system; `false` on every other verdict, and on a `went_back`
    left to the next boot (marking the boot good or kept failed: nothing reboots now). A
    reboot that fails is a second `boot.judged` of the same boot, `went_back`, `reboots`
    `false` and `error` (`the reboot failed: …`): no reboot comes from the gate. A reboot the
    shutdown itself stops is the reboot coming, and writes none.
  - `install.finished`, `install.failed` — `release`, and `reason` (failed): a run of the VM's
    first install that brought it to its end, or that failed (a run stopped by a reboot or a stop
    writes nothing; the boot runs it again). A Docker install's journal holds the jobs its
    backup and restore verbs run (no verb reads it there).
  - `cert.expiring` — `reason`, the warning `status` gives: a byo install's certificate within 30
    days of its end, or past it, journaled as the daemon starts and once a day.
  - `network.no_ipv6_route` — `reason`, the warning `status` gives: IPv6 on and the primary link
    a minute or more without an IPv6 default route, once for each such stretch.
  - `service.down` — `target` (the service), `state`, `reason` (as `ps` says it: `exited 137
    (SIGKILL), OOM-killed (memory limit 96 MiB)`; an operator's `stop` that exits non-zero is one
    too, `exited 143 (SIGTERM)`): a service that becomes down — down, as `ps` judges it, at a look
    after a whole one where it was not — once a stretch while the looks are whole (a crash loop
    between `restarting` and `exited` is one). A look that is not whole forgets the stretch, so a
    service still down after it is journaled again: the daemon's start, a look skipped while one
    of its jobs runs, a reboot or power-off it scheduled drains, the install's lifecycle lock is
    held (an install, upgrade, rollback, provision, reset-db or a service verb; read from the
    kernel's lock table, never by taking the lock) or the boot unit brings the stack up again, a
    look during which any of these began or ended — a job claimed or ended, a reboot scheduled or
    cancelled, the lock taken even once (each take sets the lock file's times, which the look reads
    before and after `compose ps`) —, and
    a look whose gate, install or `compose ps` does not read, or whose read outlives 30 seconds
    (logged once a stretch: `the service watch skips its looks: …`, the gate's refusal or the read's
    error, then `the service watch looks again`). An
    event the journal refuses is journaled at the next look. The VM's daemon looks every minute
    once the health gate judged the boot, and not before anything is installed; docker inspect
    reads only the services a look sees down. A restart its restart
    policy made is no event: `ps --json` gives each container's `restarts` and `oom_killed`. A
    Docker install has no such watch: its `status` names a service down. `GET health` and
    `health` answer the services as they are (`not ready: api exited with code 137`; a verdict is reused for 5 s).
  - `backup.config` — `reason`: `changed through the app socket: <the settings changed>`
    (`destination`, `rclone_config`, `recipients`, `retention_days`, `schedule`, `profile`; the
    values never), and `via`: `app`, each time a service `host_api` names saves the backup settings.
    In this entry and the changes' below, `service` beside an `app`'s `via` names the service whose token
    the request carried (absent before the upgrade that gives each its own).
  - `network.changed`, `ssh.changed` — a change of the VM's network or of SSH's sources: `action`,
    `target` (the NIC's role; absent for the primary NIC and for SSH), `via` (the socket the
    request came by: `app` or `operator`). `set` and `reset` carry `reason`, the new settings (a
    reset's none; SSH's first 20 sources), and, when the change awaits confirmation, `deadline`,
    when it is undone without one. `confirmed` and `reverted` settle it; a `reverted` no request
    asked has no `via` and a `reason`: `not confirmed in time`, `the host daemon restarted before
    it was confirmed`, or `the VM restarted before it was confirmed`. How a change ends is kept
    in `/usr/local/<name>/.stowage-settled-*` until the journal holds it, so the daemon's next start
    writes what one stopped before that, or the boot, left. A request that changes nothing, and a
    change that could not be applied, undone at once, write none.
  - `uplinks.changed` — `uplinks auto`, `prefer` or `force`: `action` (`set`), `reason` (`auto`, `prefer
    ROLE`, `force ROLE`), `via`; none when the mode is the one in force.
  - `service.action` — a service stopped, started or restarted by request: `target`, `action`,
    `state` (`done` or `failed`, the request's answer saying why), `via`. The action runs to its
    end (10 minutes at most) though its client goes away.
  - `set.changed` — elements of a nftables set changed through the sockets: `target`
    (`<table>/<set>`), `via`, `added` and `deleted` (the elements the requests gave that nft
    took, held already or not).
    These three, and a `network.changed` without a `deadline`, are written at once the first time;
    the same `action`, `state` and `via` on the same target within the hour are counted, and one
    entry at the hour's end, as the daemon stops, or before any other entry of that target
    says how many (`changes`; a first's is 1) with the last's `reason`, and so on each hour that has any. A
    target's last entry is its last change. A daemon killed loses the count under way. The
    daemon writes every change's entry just after making it, `at` the time it was made; one the journal
    refuses (a full disk) is kept and written a minute later, or with the next.
    The journal tells the operator what happened; it is no proof against a service whose token
    leaked, which can ask for enough other changes and jobs to push older entries out: `events
    --follow` run from another machine keeps them.
  - `<short>-stow events` prints the entries after `--after` (default 0), one per line (`--json`:
    the daemon's JSON), and says when entries asked for are no longer kept. `--follow` then waits
    for more until interrupted; a daemon it cannot reach (a restart) is asked again from the same
    number, after a wait that doubles from 1 s to 30 s. Each request is given its wait (60 s
    following) and 2 minutes to be answered, then counts as the daemon not reached, so a daemon
    that takes one and never answers is asked again. It runs on the VM, so a reboot ends it with
    the VM: run it again after the boot.
- The app socket: when `shapes.kairos.host_api` names services — in the OS's release or in the
  release the install runs when the daemon starts (an upgrade's boot brings that one up first, so
  its services reach the socket though the new release names none; it stays served for that boot;
  an installed release its kept installer cannot tell is logged, `no service of the installed release reaches the app socket: …`) — the daemon also serves its API on `/run/<name>/app/app.sock` (0666, in a 0755 directory beside its socket), and every
  request there must carry `Authorization: Bearer <token>`, the calling service's own token (64 hex
  digits, in its container's `STOWAGE_HOST_TOKEN`; the install's `.env` holds it as
  `STOWAGE_HOST_TOKEN_<SERVICE>`, the name upper-cased, `-` and `.` as `_`), generated at the first
  install or by the upgrade to the first release that names the service (or, like the backup key, by
  the boot of the same release published again by a Stowage that needs it), and dropped by the
  upgrade to one that no longer does; before an install records one, or with another token, the answer is 401.
  A service reaches the routes of the groups `host_api` gives it in the release the install runs, every
  group in the list form; another route answers 403, naming the group it lacks:
  - `status`: every `GET` the app socket serves — `status`, `services`, a service's `logs`, `health`,
    `updates`, `job`, `events`, `network`, `uplinks`, `lan`, `ssh-allow`, `rollback` and `reset-db` (what each
    would do), `backup/config`, `backup/status`, `backup/list`. A service that starts a job reads how it
    goes (`job`, `events`) with this group;
  - `sets`: `POST nftables/<table>/sets/<set>`;
  - `backup`: `POST backup`, `backup/config` and `backup/verify`;
  - `network`: `POST network`, `network/confirm`, `network/revert`, `network/reset` and `uplinks`;
  - `lifecycle`: `POST services/<service>/<action>`, `upgrade`, `rollback`, `reboot` and `shutdown`.

  An install made by a release built with Stowage 0.73 or earlier holds one `STOWAGE_HOST_TOKEN` for every service: the
  daemon of the OS that upgrades it takes it, for every group, until that upgrade replaces it. The same release published again keeps it
  beside the new ones until the next upgrade, as the VM may fall back to the OS that reads it.

  `POST /v1/nftables/<table>/sets/<set>` (`{"add": […], "delete": […]}`, 1 to 1024 elements)
  feeds a named set of a service's nftables table (`services.<name>.nftables`, the table the
  service's name): a table no service has, or a set its file does not declare, is 404, a set an
  input fills (`services.<name>.sets`) 409; any service given the `sets` routes feeds any table's sets
  (`services.<name>.feeds` makes a load of the table recreate it); each element
  is an IP address, a prefix, a port (0 to 65535) or a range of two of one kind (low first, one
  address family), or their concatenation (`a . b`), written as such — a host
  or service name, which nft would resolve, and anything else 400 before nft runs; it answers `{"added": N, "deleted": M}`.
  Without `services.<table>.flush_conntrack`, it ends no flow: one an element removed admitted
  stays open until it ends. With it, the flows of the elements nft changed end, as a start's
  change of a set an input fills ends them (host.md: the set listed before and after, the
  connection-tracking table read only when an element changed — one added that the set held
  already changes nothing —, the entries matching an element changed deleted, the others kept),
  and the answer adds `"flows_ended": <entries deleted>`. It never flushes the whole table: a set
  whose key type is not matched to flows (an interface, a mark, a MAC address…), or a listing or
  a deletion that fails, keeps the flows the set judged before, the elements changed all the same,
  and answers `"warning": "services.<table>.flush_conntrack: the flows of the elements changed in
  the set <set> are kept, as they judged them before: …"` (logged by the daemon too). The additions run
  first, then the deletions, each its own nft command: a deletion nft refuses (an element gone
  already) leaves the additions made, whose flows end all the same; the answer is then 400,
  `{"error": "<nft's refusal>", "added": N, "deleted": 0, …}` with the flows' fields. A deletion
  of entries that fails midway warns that some of those flows may have ended (`flows_ended`: the
  entries deleted before the failure), the others kept. A read of the table the kernel reports
  changed under it is read again once; changed again, the flows are kept, with the warning.
  The operator's routes answer 403 there, token or not: `provision`, `reset-db` (its plan
  excepted), `secrets export`, `secrets rotate`, `secrets set`, `secrets show`, `exec`, `restore` and `backup config --remove`
  (`DELETE backup/config`), run over SSH alone, and so does an `upgrade` with `skip_backup` (the
  backup a failed migration is restored from) or with `inputs` (values the install records,
  secrets among them). `network` stays the app's, `revert_secs` 0
  included: a service given the `network` routes can move the VM to an address nothing reaches, which
  the console undoes. Of the backup settings, the app changes the schedule and the profile. The ones
  that can lose the backups, or hand them to another — the destination (a remote of the
  operator's rclone config, and a path), the recipients and the retention — are the operator's:
  from the app, saved or tried by `backup verify`, each answers 403 (`destination: the operator's
  to change, backup config over SSH (backup config --open lets the app change …)`), the whole
  request with it. A console saving its whole form passes when they are unchanged (the recipients in any order). `backup
  config --open` (kept in `<dir>/backup-settings.open`) lets the app change those three too, as a
  console that sets them needs: a service whose token leaked can then send the backups to another
  of the operator's remotes, to its own keys, or have them deleted. `--close` takes it back.
  `backup config --lock` (kept in `<dir>/backup-settings.lock`; a lock file that cannot be read
  counts as one) leaves the app none, opened or not: it then saves and verifies the settings unchanged
  alone; `--unlock` takes the lock off and opens nothing. Removing the settings keeps both marks.
  What keeps the app from more (`--lock`, `--close`) is written before the settings, what lets it
  change more after them, so a refused or interrupted request never leaves it more than it had. Kept
  on the host (`keep_local`), one more backup deletes the oldest: the schedule and `POST backup`
  are then the operator's too, until `--open`; an `upgrade`, which the app may still ask for,
  takes its own backup first, which deletes the oldest too. The
  schedule can still postpone the backups sent to a destination: each change is journaled. The rclone config — the remotes and their credentials —
  is the operator's, open or locked, as is `keep_local`: an `rclone_config` from the app, saved or verified, is
  refused, the saved one too (GET never shows it, and an answer to whether a config is it would
  let the app test guesses of its secrets) (403, `rclone_config is the operator's: rclone runs the
  programs its options name, as root on the host; backup config over SSH`), so before the
  operator's first `backup config` the app sets nothing. Each operator's save of an rclone config
  keeps its SHA-256 in `<dir>/backup-rclone.sha256` (written before the settings, removed with
  them); on the VM, a saved config whose digest is not that one — saved before the digest was
  kept (a service may have saved it through the app socket under an earlier release) or edited
  on disk — is never run: a backup (scheduled, before an upgrade, or now), `verify`, `list` and
  `restore` fail with `the saved rclone config is not known to be the operator's … it is not run
  until the operator saves one over SSH` (409), and `backup status` and the app's settings say so
  (`rclone_config_from`: `unknown`) until the operator saves one again
  (`backup config --rclone-config FILE`; saving other settings keeps the doubt). A config the
  operator's `verify` proposes unsaved runs. On Docker, which has no app socket, every saved
  config is the operator's. The journal named an app's change of it (`backup.config`, `changed
  through the app socket: …rclone_config…`).
  The daemon
  runs rclone as root on the host's network, and its options name programs it runs (sftp's
  `ssh`, a `*_command`, S3's `credential_process` through a credentials file). Each change the app makes is
  journaled (`backup.config`; a save changing nothing, none).
  A daemon serving elsewhere (the hidden `--socket`) says so, as the services still mount
  `/run/<name>/app`. The services named, and only they, mount `/run/<name>/app` read-only at `/run/stowage-host`
  and are given `STOWAGE_HOST_SOCKET=/run/stowage-host/app.sock` and `STOWAGE_HOST_TOKEN`, each its own,
  (through the front's compose file, `stowage-front.yaml`). A Docker install records no token and
  mounts nothing.
- The daemon's API is JSON over HTTP on the socket, under `/v1`: `GET status` (`format`,
  `previous` and `inputs` as `status --json` gives them, above; with `?values=true`, `values` as
  `status --json --values` gives them (the operator's socket alone: the app socket answers any
  `values` query 403);
  `boot`: the system Kairos booted, as immucore marks it in `/run/cos` — `active` (a `kairos.ram`
  boot too, which Kairos marks so), `passive` (the fallback), `recovery` (also while it resets the
  disk: `autoreset_mode`) or `live` (an installer's medium) —, absent off Kairos;
  `reset_failed`: on the recovery system, the reset that lays the system out failed in this boot,
  so the VM stays there — a disk's first boot's, once `cos-setup-network.service` (Kairos's
  `network` stage, which runs it) has ended with the reset still due (`/oem/01_reset.yaml`
  there, `/oem/.autoreset.skip` not): `the first boot's reset failed: …` and, from the end of
  the OS bundle's reset step's log (`/oem/.<name>-first-reset.log`, root's alone: the first
  boot's layout's record of udev's watch, udev's queue, the reset's debug output, its exit status), the step's own lines and the reset's errors (never
  its debug output), the last 15 joined by ` | `, each cut at 300 characters — or `the image's
  reset step left no log`, or `its log tells no error`;
  or `kairos-reset.service`'s (a boot with `kairos.reset` on its command line):
  `kairos-reset.service failed: ` and the unit's last 15 journal lines joined by ` | ` —, absent
  otherwise; `status` prints it after
  the boot (`boot       recovery (the first boot gave up: …)`);
  `fallback`: Kairos booted the passive system; `on_trial`: the boot runs an upgrade's new system, which the gate has not judged yet; `boot_id`: the kernel's id of this boot, which changes with every reboot; `boot_settled`: this boot is over — `<name>.service` (the boot's install, upgrade or going back) and `<name>-health.service` (the health gate, ordered after it) have each ended: active, failed, absent, or inactive with no job queued (skipped by its condition, stopped, or never started as a dependency failed) —, so what the status says of this boot changes no more but by a job (`false` while either runs or is queued, or when their state cannot be read; `true` on Docker, which has no boot units); `boot_judged`: the health gate's last verdict in this boot, its `boot.judged` entry (`seq`, `verdict`, `on_trial`, `reboots`, and when set `reason`, `kept`, `error`; kept through the journal's rotations), absent before the verdict, and when it cannot be told, `boot_judged_error` then saying why (this boot's id or the journal cannot be read) — settled with an install, no `boot_judged` and no `boot_judged_error`, the gate ended without a verdict, which `status` says (`judged     no verdict: …`; `judged     unknown: …` for an error); a `went_back` whose `reboots` is `false` gets no reboot from the gate; `status` prints `judged` with the verdict, and `settling` while the boot is not settled (or the units' state cannot be read); `registry_login`: the host the VM holds a login for (`registry-login`; the release's own registry's or the mirror's), never the login, absent when it holds none, and `registry_login_error` when the file held cannot be read (naming it and the fix; `status` prints `login      unreadable: …`); `events`: the event journal's last `seq`, 0 before the first, which a client follows with `GET events?after=` — `null` when the journal cannot be read, `events_error` then saying why (a client never takes a cursor from such a status); `failed_boot`: the last boot the gate found
  unhealthy — `release`, `at`, `reason`, `kept` when the gate kept it, `dir`, `seq` (the event journal's last entry as it was kept); absent once the journal's last verdict, after it in the journal, is a boot on trial (an upgrade's) judged `healthy` — the passive system's boot after a fallback keeps it told), `GET health` (`{"ready", "reason"}`), `GET services` (each with its `exit_code`, and when set — each absent when false, 0 or empty — `id`, `oom_killed`, `mem_limit_bytes`, `restarts`),
  `GET services/{service}/logs?tail=N`, `POST services/{service}/{restart|stop|start}`,
  `POST provision` (an optional `{"set": {"KEY": "VALUE"}}`, as `provision --set`), `GET reset-db` (`{"target": {"version", "revision"}, "plan", "token"}`: the release a reset
resets, what it does, and a new token, which replaces the last; refusals as `reset-db`'s, a
running job and a scheduled reboot included), `POST reset-db` (`{"confirm": {"version",
"revision"}, "token", "no_provision"}`, 202, a job; refused without `confirm`, with a release
other than the one the install runs, and without the last GET's token, which it uses up; `GET
reset-db?new_baseline=true&channel=&version=&unordered=` and `"new_baseline": true, "channel", "version",
"unordered"` in the POST, `confirm` then naming the release found, cross a baseline (`unordered`
as `upgrade`'s, given to both); a channel or version without it, `unordered` without `version`,
or `no_provision` with it, is a 400; a token is good for the plan its GET showed alone — a
crossing or not, and its target — and another is refused: `reset-db's token is the GET's that
showed another plan: look again`), `GET updates?channel=&version=` (`left_by_rollback` marks a release the
  install went back from; `rewrite` the running release offered on the passive system; `needs_unordered`, with `version`, a release under a `command` scheme other than the one the install runs, which `upgrade` takes only with `unordered`; `checks_installer`, an upgrade to it downloads its installer to check it before the OS is written; `takes_inputs`, an upgrade to it gives the boot into it the inputs it adds — it moves the install to another release, published by the host daemon's Stowage or by 0.43.0 or later), `POST upgrade` (`{"channel", "version", "confirm": {"version", "revision"}, "reboot", "skip_backup", "dry_run", "unordered", "inputs": {KEY: value}}`, 202; `inputs` are the inputs the release adds, staged for the boot into it (above), the operator's alone; `unordered` without `version` is a 400; with `dry_run`, every check before the job and no job: 200, `{"to", "slot", "does", "backup", "unchecked"}`, the release the upgrade writes, the slot written, what the boot into it does, whether a backup comes first, and — when set — why the install's values are left to the boot into it), `GET job?since=N` (`log_total` is the line to ask from next; the last job's `started` (its identity), kind, target, state — `idle`, `running`, `done`, `failed`
  — and its log from line N; `result`, what a job that is done found: `backup-verify`'s and `backup-remove`'s message;
  `reboot`, `{"action", "drain_secs"}`, the reboot a job that is done scheduled as its last step), `GET events?after=N&wait=S` (`{"events": [...],
  "last", "dropped", "truncated"}`: the journal's entries after N (default 0), at most 200,
  oldest first; `last` the last entry's `seq`; `dropped` the journal's floor, every entry up to
  it gone (0 when none is); `truncated` when the journal no longer holds N's successor — N is
  below `dropped` (the entries answered are then those after `dropped`) — or N is past `last` (a
  journal started again). A truncated answer comes at once, whatever `wait`: a client goes on
  after `dropped`, or, past `last`, from 0 (then after `dropped`), and never asks the same N
  again, which would be answered the same. With
  nothing after N and `wait` S from 1 to 60 (default 0, more refused with a 400, as is a bad
  `after`), the answer waits until an entry is appended — the daemon's own at once, the health
  gate's within half a second — or S seconds pass (then empty), or the daemon stops), `GET rollback` (`{"from", "to"}`: the release the install runs, the
  one the passive system carries; refusals as `rollback`'s), `POST rollback` (`{"confirm":
  {"version", "revision"}, "dry_run"}`, 202, a job; with `dry_run`, every check before the job and no job, `confirm` optional: 200, `GET rollback`'s answer and `checks`, the lines of the install's own rollback dry run, which the job logs), `POST reboot` and `POST shutdown` (`{"drain_secs"}`, 202), `GET network` (`{"live":
  {"interface", "mac", "addresses", "gateway", "gateways6", "dns"}, "source": "override|install|dhcp",
  "override", "install", "pending": {"previous", "deadline", "secs_left"}}`; `install` is the
  network `vm create` gave, DHCP or static, which `network reset` returns to while its networkd
  file applies it (`source` `install`) — absent when the VM's
  cloud-config predates its record (`source` `install` then means a static network the answer does
  not detail) or when the record does not read (logged); `source` is `override`, `install` (that
  network) or `dhcp` (the OS's default); `previous` null is the cloud-config's network), `POST network` (`{"mode", "address", "gateway", "ipv6", "address6", "gateway6",
  "dns", "revert_secs"}`; `ipv6` absent is off), `POST network/confirm`, `POST network/revert`, `POST network/reset`
  (`{"revert_secs"}`), each answering `{"message", "override", "pending"}`, `GET backup/config`
  (`{"configured", "destination", "rclone_config_set", "rclone_config_from" (`operator`, or `unknown`: not run), "recipients", "retention_days", "schedule",
  "profile", "profiles", "locked", "open"}`, and `kept_on_host`, `{"backups", "bytes"}`, when the host keeps any), `POST backup/config` (`{"destination", "rclone_config", "recipients",
  "retention_days", "schedule", "profile", "lock", "open"}`: a field left out, or an empty `recipients`, keeps its
  value; answers the settings; `lock`, which `backup config --lock` / `--unlock` set, and `open`,
  which `--open` / `--close` set, alone or with other settings, are the operator's: refused on the
  app socket (403); `POST backup/verify` refuses them, 400), `DELETE backup/config`, `POST backup` (`{"profile",
  "if_configured"}`: 202, a job, the target the backup's file name; with
  `if_configured`, 200 `{"skipped"}` without settings, before the install, or when the release
  has no `pg-age-rclone` backup or the OS no runner), `GET backup/status` (`{"settings", "next",
  "running", "last"}`), `GET backup/list` (`[{"name", "size", "time", "dropped_profile"}]`, `dropped_profile` true for a profile the release no longer declares, left out otherwise), `GET backup/remove?object=O`
  (what `backup remove --dry-run --json` prints; `last=1` is `--last`), `POST backup/remove` (`{"object",
  "where", "objects": [names], "last"}`, `where` and `objects` as the GET answered them, which
  confirm the removal — 400 without `where`, 409 when it would now take anything else —: 202, a
  `backup-remove` job, the target the object; the operator's socket alone), `POST backup/verify`
  (no body, or `POST backup/config`'s fields to try unsaved, checked at once — 400 when invalid
  —; 202, a `backup-verify` job, the target the destination: done, its
  `result` is the message; failed, its `error` the destination's reason), `POST
  secrets/export` (`{"recipients"}`: `{"file"}`, the armored file), `POST secrets/rotate`
  (`{"key", "pass": "stage|swap|finish|replace"}`, 202, a job), `POST restore` (`{"object", "identity",
  "confirm": {"version", "revision"}, "unrecorded"}`, 202, a job; `unrecorded` is `--unrecorded`). Every 202 that starts a job answers
  `{"job", "target", "started", "events"}`: the job's kind and target, its `started` (its
  identity, as `GET job` and the journal's `job` give it) and the journal's last `seq` once its
  `job.started` was written, which its `job.ended` (and its reboot's entries) come after — `null`
  when the start could not be journaled, with `{"events_error": "the job's start could not be
  journaled: …"}` beside it (absent otherwise): a client then takes no cursor from it. An error is `{"error": "…"}` with a 4xx or 5xx status, and a refusal (a rule said no, nothing changed) `{"error": "…", "refused": true, "fix": "…"}`, the fix advice for a person that holds on the VM, absent when none does, which the verbs exit 3 on (an answer without `refused` is a failure, fix or not); a body with an unknown field is refused. `kit`, `reset-db`, `restore` and `secrets export|rotate|set|show` are refused (409) while the install runs another release than the OS carries (`the install runs <name> <v> (revision <r>), not this OS's <name'> <v'> (revision <r'>): <verb> runs on the release the OS carries`), with no fix: `status` names the two releases, which an upgrade or a rollback brings to one. A body the daemon cannot take as given — a network change or its revert window, a backup config, an export's keys — is refused, 400 with `refused`.
- A disaster recovery: `secrets export --recipient age1…` while the VM lives (the file kept off
  it), backups to a destination off it; on a new VM, `vm create --secrets FILE` (the file
  decrypted) installs with those secrets over SSH, after `systemctl start <name>.service` (a
  start the boot cancels, `Job for <name>.service canceled.`, is tried once more once
  `systemctl is-system-running --wait` returns, 10 min at most, unless the unit failed; a failure
  then fails the create, the VM kept), then `backup config` with the same destination, `backup
  list` and `restore OBJECT` load the data back (proven by the backup's seal, under the key the
  export carried). The front's local CA (`--tls internal`) goes
  with the secrets: the new VM's front issues from the same root.
- Not yet: secrets sealed in an encrypted answers file.
- The firewall: the bundle's `/etc/nftables.conf` holds a table of the project's own (`inet
  <name>`, flushed by itself on each load, never the whole ruleset: Docker's rules stay) whose
  input chain drops by default and accepts the loopback, replies (`ct state
  established,related`), ICMP and ICMPv6 (behind extension headers too), DHCP's answers (UDP 67→68, 547→546), SSH per
  `/etc/nftables.d/ssh.nft` (the bundle's is open to every source; `vm create --ssh-allow`
  replaces it until `ssh-allow set` replaces it in turn) and the install's ports per `/run/nftables.d/<name>-ports.nft`, which each start
  of the install writes: the front's that something serves on (`tcp dport { <http port>, <https port> }
  accept` with a front route in a TLS mode; `tcp dport { <http port> } accept` for a front of L4
  routes alone in `acme` mode, the HTTP-01 challenge of their certificates; none otherwise, nor in
  loopback mode); from the stack's bridges, the ports the stack reaches the L4
  routes' services on, on the host's network (`iifname "br-*" <protocol> dport { … } accept`,
  see "L4 routes on the VM" ([installer](installer.md))); a route with `tls` (`tcp dport <port> accept`, in a TLS mode alone, from
  every source: the front filters them, whatever its upstream); and in every mode each other `l4`
route's whose service runs (none for a service whose profiles are all off) (`<protocol> dport <port>
  accept`, or, with an `allow_input`, `… ip saddr { <its IPv4 sources> } accept` and `… ip6
  saddr { <its IPv6 sources> } accept`, widest first: an address as its /32 or /128, an
  IPv4-mapped IPv6 one as IPv4, a CIDR's host bits cleared, one another holds left out; none for
  a family the list holds no source of, nothing while the list is empty; a value that is not an
  allowlist fails the start). A route with a bind address is accepted on it alone (`ip daddr
  <address> …`, or `ip6 daddr`, its family's rules alone); the front, and a route, on a
  `host.interfaces` role (`front.interfaces`, a route's `interfaces`) on those interfaces alone (`iifname "<role>" …`, `iifname { … }` for more than one); and on each
  role a service intercepts on (`services.<name>.transparent`), what the kernel hands a
  transparent socket (`iifname "<role>" meta l4proto { tcp, udp } socket transparent 1 accept`):
  a packet the service's table steered to its own socket (TPROXY), its destination a remote
  host's still, which the drop would otherwise take. Every input not accepted is dropped,
  so a boot drops the routes' ports until the install's start writes the file. Its forward chain
  (`priority filter - 1`, ahead of Docker's; policy accept) judges what the VM routes for others,
  IPv4 and IPv6 alike (one `inet` table), whatever Docker's own FORWARD policies are: it includes
  `/usr/local/<name>/nftables.d/*.nft`, on the persistent partition, where each start writes
  `<name>-bridges.nft`, the bridges the stack's networks name otherwise than `docker0` or `br-…`
  (`com.docker.network.bridge.name` of its own bridge networks, and of the external ones it joins
  as the engine reports them, `docker network inspect`: `iifname "<bridge>" accept`, `oifname
  "<bridge>" accept`), so a boot reaches the containers Docker restarts on them before the
  install's start (no file when none is named), and removes `<name>-l4.nft`, where earlier
  releases kept their L4 allowlists. Ahead of it (`priority filter - 2`), a chain of its own,
  `hold`, includes `/usr/local/<name>/nftables.d/*.hold`, where each start writes
  `<name>-front.hold` while the front answers on some roles alone (`front.interfaces`, an L4
  route it terminates TLS on with `interfaces`) outside loopback mode: Docker translates the
  front's published ports (those something serves on, as above) to its container, so the input
  chain never sees them, and these rules drop every packet, in its original direction, of a
  connection to one of them (`ct direction original ct status dnat ct original proto-dst {
  <ports> }`, an established one's too once the holds change) forwarded to a container bridge
  (`oifname "br-*"`, a rule alike for `oifname "docker0"` and for each named bridge: another
  translation to such a port, a cluster's service address, is not judged) and arriving on any
  interface but those roles' (`iifname != "<role>" drop`, or `!= { "<role>", … }`) — a
  container on a bridge included, the stack's own reaching the front by its routes' names on
  their network, an external network's container through the VM's address refused; a drop in
  that chain is final whatever the forward chain accepts after (an earlier release's bundle
  includes no `*.hold`: a rollback never loads it). The file goes while nothing is held
  (values that do not read hold the spec's ports, `http_port` and `https_port`, the front's
  unless the install moved them). After its includes, the forward chain accepts
  replies (`ct state established,related`) and what enters or leaves Docker's bridges by their
  names (`iifname`/`oifname` `"docker0"` and `"br-*"`), which Docker's own chains judge after it;
  includes `/run/nftables.d/forward/<name>-forward.nft`, which each start of the install writes,
  one rule per role and the role it forwards to (`iifname "<role>" oifname "<out>" accept`, a
  `tun` role by its `device`); and drops every other packet forwarded between the host's own
  interfaces (`counter drop`), so a boot forwards nothing between them until the install's start
  writes the file, and a release that forwards nothing leaves no file. The ruleset is loaded again
  (`nft -f /etc/nftables.conf`) when any file changed; a load that fails fails the start, leaves
  no ports nor forwarding file (the next start loads it again) and puts the persistent partition's
  files back as they were. Outbound traffic is Docker's and the OS's to judge; the input rules
  serve what reaches the host itself: the L4 routes' services, the front's ports Docker's userland
  proxy takes (an IPv6 client of a bridge without IPv6). Docker's FORWARD policy is DROP for IPv4
  (and for IPv6 where its `ip6tables` is on), so a stack routing for others (a VPN exit node, a
  gateway between two NICs) declares the roles it forwards between
  (`host.interfaces.<role>.forward`): besides the forward chain's rules, each start of the install
  gives the chain `STOWAGE-FORWARD`, which Docker's `DOCKER-USER` jumps to (inserted
  when missing), for `iptables` and `ip6tables` (Docker's iptables backend, the VM's; IPv4's
  alone on a kernel running without IPv6, `ipv6.disable=1`), one rule
  per role and the role it forwards to (`-i <role> -o <out> -j ACCEPT`) and one for the replies
  (`-i <out> -o <role> -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT`), nothing new into
  the role, in one `iptables-restore --noflush` each that replaces the chain's rules alone. This
  accept leaves the judging to the stack's own table (a service's `nftables`, whose forward chain
  decides what is forwarded and masquerades it): it does not make the role forward anything by
  itself. Each start gives the rules again (a chain flushed or edited meanwhile holds again);
  `/run/nftables.d/<name>-forward.rules` records what the chain may hold, written before the rules
  are given, and `/run/nftables.d/<name>-forward.rules.applied` that every table took them (a boot
  empties both); a release that forwards nothing removes the chain and `DOCKER-USER`'s jump
  to it, and with no record left iptables is not touched. A failed `iptables` fails the start (`the
  forwarding between the host's interfaces (ip6tables): …`), and the next start gives the rules
  again. A Docker host's chains are recorded the same way, under `/run/<name>-gateway-<8
  hex>-forward.rules` and `…-allow.rules`, each with its `.applied` mark (and the allowlists'
  `…-allow.held`, once a start as root saw them hold), and its input table's script as
  `…-input.nft` with its `.applied` mark (see "A Docker host's gateway" ([tuning](tuning.md))).
