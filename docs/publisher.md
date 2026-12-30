# The publisher (`stowage`)

[README](../README.md) · [Documentation index](../README.md#documentation)

A project is a directory holding `stowage.yaml`. Every path in it is relative to that directory.
Start from [examples/minimal](../examples/minimal/) (the smallest complete project) or
[examples/stateless](../examples/stateless/) (no database, nothing built and no front: one pulled
image served by an L4 route alone, its pages rendered into compose `configs:`, a volume given its
user's uid; installed end to end on Docker, its chart linted) or
[examples/full](../examples/full/) (every spec key in use, and a working stack on Docker,
Kubernetes and a Kairos VM: stand-in services that migrate a real Postgres through two roles, a provision hook, an
optional search extension it takes the URL of; its chart runs them with the database embedded or external, the
external one's URLs given as secret inputs, the hook's in-cluster URL given by its ConfigMap). All three are lint-clean,
and they run end to end on Docker (`make e2e-docker`, `make e2e-stateless`, `make e2e-full`), Kubernetes (`make
e2e-k8s`, `make e2e-full-k8s`) and a Kairos VM on TrueNAS (`make e2e-vm`, `make e2e-full-vm`).

**The loop**: write or edit `stowage.yaml` → `stowage lint --json` → fix every `error` finding →
`stowage plan` to see what a ship would build. Lint errors block `ship` and `promote`; warnings
do not.

**Accepted warnings** (`lint.accept`): a warning a project weighed and cannot avoid (a VPN's
`cap_add: [NET_ADMIN]`, a host sysctl meant for the host's namespace alone) is accepted for a
while, with its reason, so a new warning is not lost among the old. `lint.accept` names a file
of the project, a YAML list of entries:

```yaml
- where: "deploy/compose.yaml: services.vpn.cap_add"   # the warning's where, as lint prints it before its message (quoted: it holds ": ")
  text: NET_ADMIN              # a part of its message, matched as it is (case and all)
  reason: the tunnel's own routes; it runs on its own network alone
  expires: 2027-03-31          # its last day (UTC), at most a year ahead
```

An entry in force accepts each warning at its `where` whose message holds its `text`: lint lists
it after the findings (`accepted: <where>: <message> (<reason>; until <date>)`, and in `--json`
under `accepted`, each a finding with its `reason` and `expires`), counts it apart (`N error(s),
M warning(s), K accepted`), and neither as a warning nor as an error; an error is never accepted.
Lint warns of an entry expired (`lint.accept: <file>: acceptance of <where> ("<text>") expired on
<date>: the warning counts again; renew it, fix the warning, or remove it` — the warning shown
again beside it), of one expiring within 30 days (`… expires on <date>, within 30 days: renew it
or fix the warning before then`) and of one matching no warning (`… matches no warning: correct
its where or text (lint prints each warning's where before its message), or remove it`), and
refuses the file (`lint.accept: <file>: …`) when it cannot be read, holds an unknown field, an
entry without its `where`, `text` or `reason`, a date that is not `YYYY-MM-DD` or is more than a
year ahead, or the same `where` and `text` twice. Its own warnings are never accepted. The
file is the publisher's alone: it enters no release.

```bash
stowage -C <project> lint [--json]                     # exit 1 on any error finding
stowage -C <project> project-version [--channel C] [--revision N] [--json]
stowage -C <project> changelog [--from V] [--to V] [--json]
stowage -C <project> plan [--revision N] [--channel C] [--json]   # build graph + inputs digests
stowage -C <project> lock [--update]                  # pin this stowage in stowage.lock
stowage -C <project> ship [--channel C] [--revision N] [--disks] [--audit-db FILE] [--audit-override REASON] [--json]   # build what changed, push, audit, move the pointer
stowage -C <project> build NODE… --out DIR [--channel C] [--revision N | --tag TAG] [--parts DIR --expect NODE=DIGEST…]   # parts of a release, for ship --parts; nothing written to the registry
stowage -C <project> inspect --parts DIR --expect NODE=DIGEST… --out DIR [--channel C] [--revision N]   # their SBOMs and VEX judgements
stowage -C <project> ship --parts DIR --expect NODE=DIGEST… [--disks] [--audit-db FILE] [--audit-override REASON] [--json]   # publish what other jobs built
stowage -C <project> workflow [--channel C] [--since YYYY-MM-DD] [--check]   # write the GitHub Actions workflows that release the project with no key
stowage -C <project> verify [<version>] [--channel C] [--revision N] [--json]
stowage -C <project> audit [<version>] [--channel C] [--revision N] [--db FILE] [--fail-on S|gate] [--os] [--all | --json | --sarif]   # the release's SBOMs, scanned: the verdict first
stowage -C <project> sbom export [<version>] DIR [--channel C] [--revision N]   # the release's SBOMs and VEX, verified, as files (SPDX, OpenVEX)
stowage -C <project> promote <version> --from C --to C [--revision N] [--audit-db FILE] [--audit-override REASON] [--json]
stowage -C <project> promote --parts DIR --expect release=DIGEST --expect inspect=DIGEST --to C [--audit-db FILE] [--audit-override REASON] [--json]
stowage -C <project> yank <version> --reason TEXT [--channel C] [--revision N]
stowage -C <project> prune --channel C [<version>]    # mutable channels only
stowage -C <project> prune --channel C --keep N      # any channel: all but its N latest and the pointer's
stowage -C <project> releases [--channel C] [--json]
stowage resolve <prefix>/<name>-installer <version>|latest --key FILE [--key FILE]… [--channel C] [--revision N] [--registry-ca FILE] [--allow-yanked] [--json]   # no project
stowage resolve <prefix>/<name>-installer --after V --channel C --key FILE [--key FILE]… [--registry-ca FILE] [--json]   # no project
stowage capabilities [--json]
stowage fetch <prefix>/<name>-installer <version>|latest opentofu DIR --key FILE [--key FILE]… [--channel C] [--revision N] [--registry-ca FILE] [--allow-yanked] [--json]   # no project
stowage -C <project> hook install [--channel C] [--disks] [--pre-commit]   # write git's post-commit hook for this project (and its pre-commit hook running lint)
stowage -C <project> hook post-commit [--channel C] [--disks]   # what that hook runs: ship a version bump in the background
stowage --version
stowage -C <project> --test-registry PREFIX [--test-push USER:ENV] [--test-pull USER:ENV|none] [--test-key KEY --test-public-key FILE] [--shapes S,…] <command>   # a test release
```

- For `plan`, `ship`, `verify` and `yank`, `--channel` defaults to the channel with
  `latest: true`, else the first by name. `--revision` defaults to 1 everywhere.
- `project-version` prints the current version, and with `--channel` also its tag. `releases`
  without `--channel` lists every channel.
- `changelog` without `--from` prints the one section of `--to`. With `--from`, it prints every
  section after `--from` up to `--to`. `--to` defaults to the current version.
- `plan` lists every node of the build graph with its inputs digest, including the OS bundle and
  disks nodes of the `kairos` shape and the `opentofu` node of a project that declares `opentofu`. It warns when this `stowage` carries no installer, when `stowage.lock` pins another version
  (or is missing, a lint error), or when the pull account's password variable is unset (`ship` would refuse).
- `lock` writes `stowage.lock` next to the spec, pinning this `stowage`'s version (see the
  contracts below). When the file already pins this version it changes nothing. When it pins
  another, `lock` refuses unless given `--update`, which moves the pin (saying so when it moves
  back to an older `stowage`); the file is rewritten, so comments
  in it are not kept. A build whose version is not a SemVer release (such as a plain
  `go build`'s `dev`) cannot pin, and a lock that does not decode is never overwritten.
- `verify` without `<version>` checks the channel pointer's release. On the `latest` channel it
  also checks the installer's `:latest` and, with the `kairos` shape, each `latest-<format>` disk
  tag present or of a format the channel's disk set has (on that disk; absent for a format the set
  has none of, one this `stowage` does not make included). A retired tag counts as absent. With a
  version, it checks that release.
- `audit` (a project that signs) checks the release as `verify` does, then reads the SBOM each
  of its images and its installer carries — not the VM's OS (the OS bundle and its disks), which
  only a VM runs: `--os` reads the VM's OS alone, and is refused, exit 3, on a release without one
  (`--os: <project> <version> (revision N) carries no VM OS: its project ships no kairos shape`,
  fix `leave out --os: the audit without it reads every other artifact`) — attested by a key of
  `signing.public_keys` (with the pull account alone), and scans each with grype
  (`docker.io/anchore/grype:v0.124.0`, its linux/amd64 image pinned by digest, on the local
  engine, as the publisher's user). `--fail-on`, the exit status and `--json` hold what was read
  alone: a finding of the VM's OS counts only under `--os`.

  **The default print is a verdict**, for a person: the release (`<project> <version> (revision
  N, <channel>, <tag>)[, the VM's OS], vulnerability database built <date>`), then `OK: nothing
  needs your attention.` or `<N> finding(s) [and <M> artifact(s) not audited] need(s) your
  attention.` — a run `--fail-on` fails never reads OK: it says `Nothing is fixable at high or
  critical, and every artifact was audited.` instead, and any failing run adds `This audit fails
  (exit 1): <why>.` (the `--fail-on` verdict) —, then `  <N> artifacts audited`. A finding is
  counted once per advisory and **source package**: the binary packages a distribution builds from
  one source (a kernel's `linux-image-*` and `linux-modules-*`, busybox's `busybox-binsh` and
  `ssl_client`), the same advisory in a bundle and its disks, or a Go module in two binaries are
  one finding. Then the release's gate, when its record is applied: `the release's audit gate
  (applied): refuses [fixable] <levels> findings[; published past it: <reason>]; it passes now` (or
  `; it fails now (--fail-on gate exits 1)`: what `--fail-on gate` would do), and under `--fail-on
  gate` `the release's audit gate, run now (--fail-on gate): refuses …; passes (exit 0)` (or `;
  fails (exit 1)`) — each followed by `, on what this audit read (not the VM's OS)` when the
  release carries a VM OS the run left out, and `, on the VM's OS alone` under `--os`, as the gate
  judged the whole release at its ship —, `<levels>` the severities from its `fail_on` up (`high or critical`; `refuses
  no finding` for `none`); each allowance of it expired since that matches a finding follows (`the
  release's gate accepted <id> in <artifact> … until <date>: expired, its findings count`). A
  record not applied says why: `the release's audit gate is not applied: <why>; nothing is
  accepted`, `<why>` the cause that holds — `published by Stowage <version>, before releases
  recorded their gate` (a Stowage before 0.67.0, ordered by Stowage's own version scheme), `its
  project declared no audit gate (audit) when Stowage <version> published it`, `its project
  declares no audit gate (audit), or a Stowage before 0.67.0 published it` (a manifest naming no
  Stowage version that reads), `its record does not read (<error>)`, or `the release's installer,
  which carries it, is not read`. `the VM's OS (the OS bundle and its disks) is not audited here:
  `<this run> --os` audits it` follows when the release carries one.

  Then the artifacts, a **module** each (the installer's platforms one module, the OS bundle and
  its disks one, `the VM's OS`), with whose it is: `the project's image`, `built by Stowage` (the
  artifacts it builds, below) or, for the VM's OS, its base (the project's `shapes.kairos` pins)
  and the packages Stowage's OS bundle adds. A module with something to act on — a finding needing
  attention (fixable at high or critical, neither accepted by the release's gate nor said not
  affected by its VEX), or an artifact not audited — is a block, those needing attention first,
  the most severe first, then those not all audited: `<module>, <whose>: <N> finding(s) need(s)
  your attention: <what fixes it>` (`rebuild it with the fix, then a ship`, `a Stowage release
  that fixes it, then a ship`, `a newer base pin or Stowage release, then a ship`), `partly
  audited` or `not audited`; then a line per source package and version needing attention, the
  most severe first: `  <package> <version> (<type>)[ in <artifacts>]: <N> advisories (<counts>),
  <fix>` — `<source> <version> (<binary packages>)` when the line stands for packages built from
  one source (the first three and `N more` past four), `in <artifacts>` when the module has
  several —, the fix `fixed when built with <module> <versions>` (a Go module; `Go <versions>`
  for Go's standard library) or `a fix exists upstream (<versions>)` (`<version> or <version>`
  when either fixes every advisory, one per branch; `<versions> (<advisories>), <versions>
  (<advisories>)` when its advisories need different ones, each of them needed); `  <artifact>:
  not audited: <why>` for each artifact not read; and its other findings, one line per standing,
  each split by severity: `fixable, lower severity: N (…): a fix exists: <what fixes it>`,
  `fixable, not rated yet: N: a fix exists: <what fixes it>` (the module's own words, above; grype
  rates these `unknown`: neither the verdict nor a gate counts them), `no fix published yet: N (…),
  the most: <source> (n), <source> (n), <source> (n)` (`all in <source>` when one), `no fix coming,
  its maintainer declines one: N (…)`, `accepted by the release's gate: N (…), the earliest until
  <date>`, `not affected: N (…): the artifact's VEX says the vulnerable code is not linked`; a
  finding in several artifacts of the module counts at its heaviest standing (in that order). A
  report of one module (`--os`, a project of one artifact) prints its block whatever it holds.
  Each block ends with a table of the module's advisories, indented under it: `SEVERITY  ADVISORY
  CVE  PACKAGE  INSTALLED  FIX  STANDING  DESCRIPTION`, a row per advisory and package (the
  copies of one advisory in one package version across the module's files and artifacts are one
  row, at their highest severity and heaviest standing), the most severe first, then by advisory,
  package and version. `CVE` is the CVEs the advisory aliases (a `GHSA-` or `GO-` id's, as the
  vulnerability database relates them), `-` when its id is a CVE or it aliases none; `FIX` the
  versions that fix it, `no fix yet` or `won't fix`; `STANDING` `attention`, `accepted until
  <date>` (the release's gate), `not affected` (the artifact's VEX), else `-` (`FIX` says the
  rest); `DESCRIPTION` the database's description on one line (`-` when it gives none), cut at 80
  characters with `…`, on a terminal to the terminal's width (no fewer than 20). On a terminal the
  header is bold, the severity in its colour, the advisory bold, the CVE dimmed, a fix green and
  none dimmed, `attention` red, `accepted` yellow and the other standings dimmed; the text is the
  same. A module on one line (below) has no table: `--all` lists every finding.

  Every other module is one line, in the report's order: `<module>, <whose>: OK; N fixable, lower
  severity; N fixable, not rated yet; N with no fix yet; N with no fix coming; N accepted by the
  gate until <earliest date>; N not affected`, each part present when it counts one and followed by
  its high and critical findings when it has some (`; 31 with no fix yet (2 high)`). The modules
  with nothing to act on or watch — every artifact read, and no finding or only findings their VEX
  says are not affected — share one line: `nothing to act on: <module>, <module>[ (N findings
  their VEX says are not affected)]`. Counts use `not rated yet` for a finding grype rates
  `unknown`. It ends `Every finding, each advisory in each file: `<this run> --all`.` when any was
  found. `<this run>` is the command line that ran (`stowage audit` with its version and flags,
  `--all`, `--json`, `--sarif` and `--fail-on` left out; the installer's `<short>-stow audit …`), so the hint
  is copied as it is.

  `--sarif` prints the report as SARIF 2.1.0 instead (not with `--all` or `--json`), for a
  code-scanning view (GitHub code scanning, among others); the exit status is the same as
  without it. It is one run of the tool `stowage` (its `version` the Stowage release that ran
  the audit), `automationDetails.id` `stowage-audit/<project>/` (`stowage-audit/<project>/os/`
  with `--os`: a view that replaces a category's alerts with its latest upload's keeps the two
  apart), and the release in the run's `properties` (`project`, `version`, `revision`, `channel`,
  `tag`, `dbBuilt`, `os`). A rule per advisory, sorted by id: `shortDescription`,
  `fullDescription` and `help` name it and its severity (`fullDescription` is the
  database's description instead when it gives one), `helpUri` its page for a `CVE-` (NVD),
  `GHSA-` (GitHub) or `GO-` (the Go vulnerability database) id, `defaultConfiguration.level`
  and `properties.security-severity` by its findings' highest severity (critical `9.5`, high
  `8.0`, medium `5.5`, low `2.0`, negligible `0.5`, none when not rated yet), `properties.tags`
  `security`, `vulnerability`, and `properties.aliases` the advisory's other ids (absent when none). A result per finding in each artifact (as `--all` lists them),
  sorted by artifact, platform, advisory, package, version, type and file: its `level` by its own
  severity (`error` at high and critical, `warning` at medium, `note` below and when not rated
  yet), its message as `--all`'s line (`<id> (<severity>) in <package> <version> (<type>) in
  <artifact>[ in <file>]: <fix>`), one location: `physicalLocation.artifactLocation.uri` the
  artifact's name, its platform and the file the package was found in when the SBOM says
  (`api/usr/bin/api`, `installer/linux/arm64`, `api` for a deb), and a `logicalLocation` of kind
  `module`, the package (`fullyQualifiedName` `<artifact>/<package>`);
  `partialFingerprints` `stowageFinding/v1` and `primaryLocationLineHash` the same hash of its
  artifact, platform, advisory, package, type and file (not its version: a finding an upgrade
  keeps stays one alert); and `properties` `artifact`, `digest`, `owner`, `package`,
  `installedVersion`, `type`, `source`, `path`, `severity`, `fixState`, `fixedIn` and `standing`
  (`attention`, `fixable-lower`, `fixable-unrated`, `no-fix`, `wont-fix`, `accepted`,
  `not-affected`, the order of the default print's). A finding the artifact's VEX says is not
  affected carries a suppression `{kind: external, status: accepted, justification: "not
  affected: the artifact's VEX says the binary does not link the vulnerable code
  (vulnerable_code_not_present)"}`; one the release's gate accepts, `{kind: external, status:
  accepted, justification: "accepted by the release's gate: <reason>", properties: {expires}}`;
  any other none: it needs looking at. An artifact not audited has no result: the invocation's
  `executionSuccessful` is false and a `toolExecutionNotifications` entry of level `error` says
  `<artifact> (<digest>): not audited: <why>`. The same report gives the same bytes.

  `--all` prints every finding instead (not with `--json`), with the same gate lines and notes
  (the gate record not applied, the VM's OS left out), by severity, highest first (the artifact, the advisory,
  the CVEs it aliases (`-` as in the default print's table), the
  package and version, its type, `in <file>` — the file the SBOM says the package was found in,
  where it says (a Go module's binary) — its fix: `fixed in <versions>`, `no fix yet` (none
  published, or the database does not say) or `won't fix` (its maintainer declines one), and the
  database's description, on one line and cut at 80 characters with `…`, when it gives one), then
  their count by severity. A package found in several files is a finding per file: the same Go
  module in two binaries is two findings, each `in` its binary. A package of an operating
  system's package database (`deb`, `apk`, `rpm`, `alpm`, `portage`) is one finding with no file,
  whatever files its SBOM entry names (the database and the package's own metadata, not its
  code); an SBOM whose files or relationships do not
  decode leaves its artifact `not audited`; an
  artifact without an SBOM by a trusted key (or whose scan failed) is listed as `not audited:
  <why>`. The installer is a subject per image of its index: `installer` (the index, carrying its
  linux/amd64 image's SBOM, what a target runs), then `installer (<os>/<arch>)` for each other
  platform's image, read from the registry's index; an index that cannot be read (or names a
  platform that is no `os/arch[/variant]`) is one subject `installer (other platforms)`, `not
  audited` with why, beside the rest of the release, which is read as ever (the gate, `audit` and
  `sbom export` alike). `--json` prints the report: `{project,
  version, revision, channel, tag, db_built, gate, subjects: [{name, platform, owner, digest, error,
  findings: [{id, severity, package, version, type, fixed_in, source, fix_state, path, vex, accepted, aliases, description}]}]}`
  (`aliases` the advisory's other ids the vulnerability database relates — a `GHSA-`'s or a `GO-`'s
  CVE —, sorted, and `description` the database's description of it, whole, its own or else a
  related record's; each absent when the database gives none. Every text grype gives — ids,
  packages, versions, aliases, descriptions — is printed and given with each control or format
  character a `?` (a description keeps its lines and tabs), so none reaches a terminal as an
  escape; `source`
  the source package the distribution builds `package` from, when grype names one other than
  `package`, absent otherwise; `fix_state`
  the database's word on a fix: `fixed`, `not-fixed`, `wont-fix` or `unknown`; `vex`, on a Go
  module's finding in a program, what the artifact's newest VEX says of it (`{status: affected}`
  or `{status: not_affected, justification: vulnerable_code_not_present}`), absent when it says
  nothing; `gate` and `accepted` the release's gate record's, below; `platform` an installer
  image's, absent otherwise; an allowance's `artifact: installer` covers every one), `owner` being who fixes the artifact's findings: `stowage` for what Stowage
  supplies (the images `front`, `backup`, `chown` and `audit`, built from its recipes, and the
  installer), `project` for the rest: the project's own images, and the OS bundle and its disks,
  whose contents its `shapes.kairos` pins (`base`, `kairos_init`) decide. `--all`'s summary splits the counts the same
  way, each side's into `fixable` (a published version fixes it), `no fix yet`, `won't fix` and
  `not affected (code not linked)` (the VEX says so; the first three leave those out):
  `  the project's: fixable 1 critical; no fix yet none; won't fix 3 low; not affected (code not linked) 35 high` /
  `  Stowage's: fixable none; no fix yet 2 high; won't fix none; not affected (code not linked) none`;
  each finding's line ends `; not affected: code not linked` or `; affected: code linked` when the
  VEX says. The total (`N artifacts, vulnerabilities: …`) and `--fail-on` leave out the findings
  the VEX says are not affected, as the gate does. A VEX that does not read is logged (`the VEX of <artifact> (<short digest>): …: its findings
  are judged without it`, the digest `sha256:` and its first 12 hex digits, as each scan's log
  line, `scanning <artifact> (<short digest>)`; `--json` and `--all` give the whole digest). **The release's gate record** (below), when its installer carries
  one, says what its gate accepted: each finding an allowance of it accepts, in force when the
  audit runs (UTC; a disk's findings are its bundle's, under `os`), is marked `; accepted until
  <date>: <reason>` (`accepted: {reason, expires}` in `--json`); one the VEX says is not affected
  is never marked. A marked finding still counts in the total and for `--fail-on <severity>`,
  which is the operator's own level, whatever the publisher accepted; `--fail-on gate` alone
  leaves it out, as the gate did. `--all` opens with the gate's line as the default print's (`gate: {fail_on,
  fixable_only, override, expired}` in `--json`), the total ends `; of which the release's gate
  accepted: <counts>`, each side's summary `; of which the release's gate accepted <counts>`, and
  an allowance of it expired since that matches a finding is
  printed after the gate's line, `the release's gate accepted <id> in <artifact> … until <date>: expired, its findings
  count` (and listed in `gate.expired`): that finding counts again. A record that does not read
  is logged (`the audit gate's record of <release>: …: its findings are judged without it`) and
  said in the default print's verdict; the gate record, when the release carries one, is applied
  whatever `--fail-on` (it only marks findings: `--fail-on gate` alone judges by it). It
  exits 1 when an artifact is not audited, and with `--fail-on
  negligible|low|medium|high|critical` (default `none`) when a vulnerability is at or above that
  severity. `--fail-on gate` takes the level and `fixable_only` from the record: it exits 1 where
  the release's gate, run now, would refuse (a finding published since, or an allowance expired
  since, counts), and where it was published past its gate, as nothing then accepts its findings.
  On a release that records no gate it is refused before any scan, exit 3: `--fail-on gate:
  <project> <version> (revision N) records no audit gate: <why>` (`<why>` as the default print's
  note says it, above) (`to go on: give a severity instead: --fail-on high`); a
  record that does not read is then an error. grype's database is fetched from grype's servers into `~/.cache/stowage/grype` (about
  1 GB, kept between audits; grype refreshes it when it is older than its servers'); `--db FILE`
  imports an archive from grype's listing (`https://grype.anchore.io/databases`) instead and
  fetches nothing, whatever the archive's age (grype's own limit, 5 days, is not applied to it).
  The database is made ready once, and only when an artifact has an SBOM to scan. A project that does not sign is refused (its releases carry no SBOM).
- **The audit gate** (`audit: { fail_on, fixable_only, allow }` in the spec, a project that signs):
  `ship` and `promote` check the gate first, before anything is built (an unsigned project, a
  `fail_on` or `allow` file that does not parse, an `--audit-db` file that is not there stop it
  there), then scan the release as `audit` does — every image's, the installer's and the OS
  bundle's SBOM (a disk carries its bundle's, which that scan judges), with the same grype and
  database — once its artifacts are pushed by digest, and before the release manifest is written,
  any release tag moves (the images', the bundle's, the disks', the installer's) or a cloud image
  of `cloud_publish` is registered, and before a channel points at it. A refused release leaves
  every tag as it was; it consumes its release number (`release_seq`). A finding at or
  above `fail_on` (`negligible`, `low`, `medium`, `high`, `critical`) that a published version
  fixes (`fixable_only: true`, the default; `false` counts those with no fix too), that the
  artifact's VEX does not say is not affected (its program does not link the vulnerable code: never
  counted, so it needs no allowance), and that no allowance in force accepts stops the ship: `release <tag>: audit: N fixable vulnerabilities at
  or above high: high CVE-… in web (libcurl 8.22.0, fixed in 8.23.0); …; no channel moves to it:
  fix them and ship again, accept one for a while in audit.allow, or ship with --audit-override
  REASON (recorded in the release)`, after printing the findings and the summary by owner. Fixed
  (a rebuilt image, a bumped pin), the same command carries on; nothing is published until it
  passes. `allow` is a file of the project's: a YAML list of `{id, artifact, package, path,
  reason, expires}` — the finding's id, the artifact it is in (an image key, `installer`, `front`,
  `backup`, `chown`, `audit`, `os` with the kairos shape — a disk's findings are its bundle's,
  under `os` — or `"*"` for any), optionally the package (its name as `audit` prints it:
  `golang.org/x/net`, `stdlib`, `openssl`) and the file it is found in (absolute, as `audit`
  prints it after `in`: `/usr/bin/containerd`) the entry is narrowed to, why, and its last day
  (`YYYY-MM-DD`, UTC, at most a year ahead: an allowance is renewed, never kept for good). An
  entry with `package` accepts its finding in that package alone, with `path` in the package
  found in that file alone (a finding whose SBOM names no file is outside every `path`), so one
  written for an upstream binary does not accept the same id in another binary, one added later
  included. Two entries that can both accept one finding (the same id, and artifacts, packages
  and paths each equal or one of them any: `"*"` beside `os`, a whole artifact beside a narrowed
  entry, an entry narrowed by `package` beside one narrowed by `path`, or the same entry twice) are
  refused, since one would undo the other's narrowing. `lint` checks the file: each field but
  `package` and `path` required, an `id`, `artifact` and `package` without spaces around them, a valid date, a `path`
  absolute and clean without spaces around it, no two entries that can accept one finding, nothing more than a year ahead, and an `artifact` a release
  of the project can carry — one of its image keys, `os` with the kairos shape, or one Stowage
  supplies (`front`, `backup`, `chown`, `audit`, `installer`), whether or not this project's
  releases carry it — refused otherwise, naming those; it warns of an entry expired (`allowance <id> in <artifact> … expired on <date>: the
  finding counts again; renew it, fix the finding, or remove it`) and of one whose last day is
  within 30 days (`… expires on <date>, within 30 days: renew it or fix the finding before
  then`), so a commit hook or a CI step running `lint` catches them before a release. It also
  refuses `audit` on a project that does not sign. `ship` logs each allowance in force that
  matched a finding, `audit: allowance <id> in <artifact> [(package P)] [(path F)] until <date>
  accepts N finding(s): <reason>` (N is 0 when the policy counts none of them today), `audit:
  allowance … expired on <date>: the finding counts again whenever the policy counts it; renew the
  allowance, fix the finding, or remove the allowance` for an expired one, `audit: allowance …
  matches no finding: remove it` for one that matched no finding (an entry with `package` or
  `path`: `… matches no finding: correct its package or path (audit prints each finding's package
  and files), or remove it`), whether or not the policy counts its finding today, `audit:
  allowance … matches only findings the release's VEX says are not affected (their binary does
  not link the vulnerable code), which never count: remove it` for one matching only those, and `audit:
  <id> in <artifact> (<package> <version> in <file>) counts: the N allowance(s) of it in force
  are narrowed to other packages or files` once per refused finding entries name outside their
  package or file (with `; the SBOM names no file for it, so only an entry without path accepts
  it` when the SBOM names none and an entry narrowed by `path` alone — or by `path` and the
  finding's own package — names it); a release that passes
  logs `audit: <tag> passes (N artifacts, M findings accepted by audit.allow)`. `--audit-override REASON` publishes past a refused finding:
  `ship` logs `audit: <tag> published past its gate (…): REASON` and records the reason (less the
  blanks around it) on the
  release manifest's artifact (the annotation `dev.stowage.audit-override`, which its signature
  covers), which `verify` and `ship` print as `published past its audit gate:
  REASON` (`audit_override` in `--json`) and a yank keeps; the gate record carries it to the
  release's readers. A release shipped again unchanged is
  judged again before a tag or the channel moves (a finding published since stops it too; a
  yanked one is refused as yanked instead). Its manifest is not written again, so it takes an
  override only when one is recorded on it already, which stands (`--audit-override` given again
  keeps it: `audit: <tag> past its gate (…) by the override recorded on it: …`, and a different
  reason given then is logged as not recorded); a release
  published without one is refused (`publish a new revision of the release (N+1) with
  --audit-override, or fix them`); such a refusal says `this ship moves nothing (a channel already
  pointing at the release stays there)`, as the channel may serve it already. `--audit-override` on a project without `audit`, or with a blank reason, is refused, and one
  given to a release that passes logs `audit: --audit-override is not needed: nothing is
  recorded`. An
  artifact not audited (its SBOM unreadable, or its scan failed) is refused whatever the override.
  An allowance matching a finding the policy does not count today (no fix yet) is in use, not
  reported. The database is grype's, kept in `~/.cache/stowage/grype` and brought up to date
  before the scan, one audit or gate at a time on the cache (a second logs `waiting for the
  scanner's cache <dir> (another audit or ship holds it)` and waits, until interrupted);
  `--audit-db FILE` (or `STOWAGE_AUDIT_DB` in the environment, as a hook ship has it) imports an
  archive instead. `audit` is the publisher's alone: no artifact carries the spec's key or its
  allow file, and changing them changes no release's inputs. **The gate record.** Once the gate
  lets a release through (it passes, an override publishes it, or an unchanged release passes on
  the override recorded on it), `ship` and `promote` attest the gate it passed on the release's
  installer index, by each signing key: an in-toto attestation of predicate type
  `https://github.com/norvexlabs/stowage/attestation/audit-gate/v1`, `{fail_on, fixable_only,
  allow, override}` — the level (`none` when `fail_on` is), whether fixable findings alone count,
  every allowance in force then (its fields as in the file, in its order; an expired one is left
  out) and the override, absent when it passed. It holds no time: each signing key whose newest
  record of the installer is another attests it (`attested the audit gate's record of <ref>` is
  logged when one does), so a release shipped again under the same gate attests none, a key added
  since attests it at the next ship, and one shipped again unchanged under a renewed allowance
  gets the new record on the same installer, which its readers take (the newest by a trusted key)
  without a new revision. A record of a key that signs no more, newer than the signing keys'
  own and another, is attested over by every signing key. Which record is newest is read from
  its referrer's creation time, which the signature does not cover: an account that can push to
  the registry can serve any older record signed for that installer again — an earlier gate of
  the release, its level and `fixable_only` included, with no time bound but its allowances'
  expiry — never one no release key signed. A promotion is a new release: its installer gets the record of the gate it passed. A
  refused gate records nothing; a yank changes none; a record that cannot be attested, or does not
  read back, stops the ship before its tags move. Readers of a release whose project dropped
  `audit` keep the record its last gated ship attested. `audit` and the installer's `audit` read
  it (above); a mirror carries it with the installer (`mirror export`). Without `audit`, nothing
  is scanned before publication, and no record is attested.
- `sbom export [<version>] DIR` checks the release as `verify` does and writes the SBOMs `audit`
  reads and their VEX, as the installer's `sbom export` does (`DIR/<artifact>.spdx.json` and
  `DIR/<artifact>.openvex.json`, each image of the installer index but the linux/amd64 one, whose
  SBOM the index carries, `DIR/installer/<os>-<arch>.spdx.json` — a folder no image key can name
  —, `DIR/index.json`; see the installer's `sbom export` in [installer](installer.md) for what
  each holds). It is the standard path to another scanner or a dashboard: `grype
  sbom:DIR/<artifact>.spdx.json --vex DIR/<artifact>.openvex.json -o sarif`; `audit --json` is
  Stowage's own shape, and `audit --sarif` gives the audit's own findings, the gate's acceptances
  among them, as SARIF. `audit --help` and `sbom export --help` say so, with examples.
- `prune` without a version deletes every release of the channel except the pointer's. With a
  version, it deletes every revision of that version, and the pointer moves back when it held
  one. An immutable channel is refused: yank instead. `--keep N` (1 or more; not with a version)
  is the channel's retention, on an immutable channel too: every release but its N latest (by
  the project's scheme; each revision is a release, a yanked one counted) and the pointer's is deleted as above (tags, disks,
  installer, chart, referrers; the index and `:latest` settled); a release the current scheme
  refuses is skipped, as `releases` does. Nothing to delete prints nothing and succeeds.
- `releases` lists the published releases, oldest first in each channel. It checks no signature.
  A release whose version the current scheme refuses is skipped with a warning.
- `resolve` answers which installer a version's release names, for a deploy tool or a CI job that
  pins releases (in an OpenTofu root using the provider, say) and holds neither the project's
  checkout nor an install; it reads the registry alone, ignores `-C` and `-f`, and refuses a test release's flags
  (`--test-*`, `--shapes`). Its first
  argument is the installer's repository, `<prefix>/<name>-installer` (the release's bootstrap
  pulls from it), the release repository being `<prefix>/<name>-release` beside it. It takes the
  release of `<version>` (by the scheme each release manifest records) on `--channel` (default:
  the one channel holding such a release — a copy no `--key` signs counts nowhere, a signed one
  yanked counts, refused unless `--allow-yanked`, and named `(yanked there)` in the channels the
  refusal lists; yanked on each, the yank is the refusal; on several, refused, naming them): its latest revision
  signed by a `--key` (a public key's PEM file, or a release workflow's identity as a JSON file, see
  [machine interface](machine-interface.md#stowage-resolve); `--revision N`: that revision alone), one not yanked before a yanked one —
  the release `upgrade --version` would take. `latest` as the version (with `--channel`, refused
  without one: `which channel is not told`) takes the version the channel's pointer names, its own
  signature checked by a `--key` (refused unsigned, and refused when the channel has no pointer:
  `the channel C has no release in …`), then that version's latest signed revision as for any
  version (a later revision of the pointer's version is taken); no
  release is spelled `latest` (`ship` refuses it); `--revision` with `latest` is refused (give the
  version to take one of its revisions). A yanked pointer is refused (`the channel C's
  release T is yanked`: give a version), and one whose release tag no longer holds it (a yank or
  a rebuild under way, or cut short: the next `ship` or the yank's end moves the pointer) fails,
  exit `1`: `… a yank or a rebuild of it is under way (or was cut short); try again once it ends,
  or give a version`. Each
  `--key` is a PEM public key file (required,
  repeatable); no other key is trusted, the release's own included. It checks that the manifest
  is `<name>`'s, names an installer, and that the registry holds that installer by digest. It reads
  with the Docker client's login (`docker login`, `DOCKER_CONFIG`), never a secret on the command
  line, and trusts `--registry-ca` besides the system's CAs (a mirror's, as the installer's
  `--registry-ca`). Without `--json` it prints `<name> <version> (revision N), channel C`, then
  `installer  <prefix>/<name>-installer@sha256:…`, `opentofu   <prefix>/<name>-opentofu@sha256:…`
  (a release with an OpenTofu package), `stowage    <version>` (left out when the
  manifest records none), `signed by  sha256:…`, for a yanked release `yanked     <reason>`, and
  the release's section of the project's changelog after an empty line (when its manifest records
  one);
  `--json` prints one object ([machine interface](machine-interface.md#stowage-resolve)). Exit `0`
  resolved, `3` refused, its reason and what to do on standard error: no revision signed by a key
  given, no such version (or revision) on the channel or in the repository, a version signed on several
  channels without `--channel`, a `--channel` that is no channel name, a version no scheme
  of the repository's releases takes, a yanked release without `--allow-yanked`, a release published without an
  installer. Exit `1` failed: the registry not read, a release manifest of the repository that does
  not decode (it could be the version asked; from a newer Stowage: resolve with that one), the installer not in the registry, a signature that could not be checked (a referrer not
  read, or one gone between two reads of it), a `--key` or `--registry-ca` file that cannot be read
  (or no `--key` at all), a `--registry-ca` that is no PEM certificate, a `--key` that is
  no public key, an argument that names no installer repository, `--revision` under 1, a test release's flag.
- `resolve <prefix>/<name>-installer --after V --channel C` lists the releases of channel `C`
  after version `V`, for a deploy tool telling an operator what is newer than its pin: each later
  version once, in the order of the release scheme the manifests record (`V` itself, any revision
  of it, and every earlier version left out; `V` need not be published), as its latest revision
  signed by a `--key`, a revision not yanked before a yanked one — a version whose every signed
  revision is yanked is listed, marked yanked; a version no `--key` signs is left out and decides
  nothing (a manifest no key signs never refuses the list); a release whose scheme does not take
  `V` (a project that changed its scheme) is left out: list after a version of its scheme; a
  release published without an installer is listed (`fetch` takes it, `resolve` refuses it). Without
  `--json` it prints `<name> <version> (revision N)` per release, `  yanked` after a yanked one,
  or `<name>: nothing after V on C`; `--json` prints one object
  ([machine interface](machine-interface.md#stowage-resolve---after)). Refused (exit `3`): no
  `--channel` (`which channel is not told`), a `--channel` that is no channel name, a channel
  holding no release a `--key` signs (`the channel C has no release signed by a key given (--key)
  in …`), a `V` no signed release's scheme on the channel takes (`V: not a version of <name> by
  the scheme of any of its signed releases on C`), a signed release with a `command` scheme
  (`cannot be listed in order`: it orders versions with a program only the project runs), later
  releases of several schemes (`are of several schemes …`: they have no one order; resolve a
  version by name). Two spellings a scheme takes as one version are listed once. Failed (exit
  `1`): `resolve`'s failures but the installer's (a signature that cannot be read fails the list:
  the release could be one a key signs), a version argument beside `--after`, `--revision`,
  `--allow-yanked`, and `--after` empty or `latest`.
- `capabilities` names what this `stowage` offers a program that runs it without a project (a
  deploy tool running `resolve` and `fetch`), one name per line (`--json`: one object, [machine
  interface](machine-interface.md#stowage-capabilities)), so the program tests a name and never
  compares Stowage versions; a name is added with its feature and never removed while the
  interface's `format` stays. `keyless-identity` (from 0.76.0): `--key` takes a release workflow's identity too.
  `release-discovery`: `resolve` takes `latest` and `--after` and gives a release's
  changelog section, `fetch` takes `latest`. A `stowage` without the command (before 0.62.0) has
  none of them.
- `fetch <prefix>/<name>-installer <version>|latest opentofu DIR` unpacks a release's OpenTofu package
  (see "The OpenTofu package" below) into `DIR`, for a deploy tool that applies the product's
  roots: it takes the release exactly as `resolve` does — the same arguments and flags, the same
  `--key` trust, refusals and failures, but a release need not name an installer — then reads
  the package by the digest its signed release artifact names (its `dev.stowage.opentofu`
  annotation; the release artifact's signature vouches for it, as for every artifact an install reads; the package's own signature is not read), and
  unpacks it into `DIR`, which must not exist yet (its parent must): it is made whole. The zip
  is checked whole before anything is written (every entry a clean relative path, no `..`,
  absolute path, backslash or drive letter, regular files only, no duplicate, at most 10000
  entries and 64 MiB unpacked, counted as read); it is written into a temporary directory beside `DIR` (files 0644, or 0755 for an executable
  one; directories 0755), then renamed to `DIR` in one step, refused when `DIR` has appeared since (`<DIR> exists`):
  two runs for the same `DIR` leave one whole package there, the other refused; a failure it
  returns leaves no `DIR` and nothing behind, and a killed run (`kill -9`, the machine stopping)
  may leave its temporary `.<DIR>.partial-*` beside it, to delete. `opentofu` is the only artifact it fetches. Without `--json`
  it prints `<name> <version> (revision N), channel C`, `opentofu   <ref>`, `unpacked   DIR`,
  `signed by  sha256:…` and, for a yanked release, `yanked     <reason>`; `--json` prints one
  object ([machine interface](machine-interface.md#stowage-fetch)). Exit `0` unpacked, `3`
  refused: `resolve`'s refusals (but a release without an installer), a release published without
  an OpenTofu package (`… was published without an OpenTofu package`), `DIR` not given (empty), already
  there (`<DIR> exists`: a directory, empty or not, a file or a symbolic link, never followed),
  under a parent that is no directory, or that does not exist (`to go on: create <parent>
  first`); `1` failed: `DIR`'s parent not readable, `resolve`'s
  failures (but the installer's), the package not in the registry, a manifest there that is not
  an OpenTofu module package with one zip layer, a zip that does not unpack.
- `opentofu push DIR <host>/<repository>:<tag>` publishes a directory that is no Stowage project
  — an OpenTofu module's repository, say — as an OpenTofu module package: the package
  `opentofu.modules` pins by digest and `ship` vendors, and that a root sources as
  `oci://<host>/<repository>//<subdir>?digest=sha256:…`. Its files are read as `ship` reads
  `opentofu.dir`'s (the `opentofu` key in the [spec](spec.md): what is never packaged, the
  symbolic links copied, the refusals, the limits), but no directory is taken for a root: a module's layout is
  its own, and `DIR` needs one `.tf` or `.tofu` file somewhere. Pass `DIR` with only what the
  package should hold (a module's tests and examples are better left out). The zip is
  deterministic (equal files, equal digest), pushed as one layer titled
  `<repository's last element>.zip`, with the registry login of the Docker configuration (`docker
  login`), trusting `--registry-ca FILE` (PEM) besides the system's CAs. The tag must be written
  out (never `latest` by default, never a digest). A tag never moves: one that already holds this
  package is left as it is, one holding another is refused (`<tag> holds another package
  (sha256:…), and a pushed tag never moves: push this one under a new tag`). A registry offers no compare-and-set: two pushes racing on a
  new tag both write it, and it keeps the last: the other run's printed reference is then held by
  no tag, which a registry that collects untagged manifests deletes. Push a release's tag from one
  place (its release workflow), and pin the reference the tag holds. It prints the
  package's reference by digest, `<host>/<repository>@sha256:…`, on standard output (`<tag>:
  pushed` or `<tag>: already held by the tag` on standard error); `--json` prints
  `{"reference": "<host>/<repository>@sha256:…", "tag": "<host>/<repository>:<tag>", "pushed":
  true|false}` (a publisher's output, for its release workflow; not the machine interface). It does not sign: sign the reference it prints with `cosign sign`
  (the release's own key, or keyless in a CI workflow), for a root that checks it; `ship` does not
  read a vendored package's signature, the digest pinned being its trust. Exit `0` pushed or
  already there, `1` otherwise: `DIR`'s refusals, no `.tf` or `.tofu` file, a reference that is not
  `<host>/<repository>:<tag>` (`want <host>/<repository>:<tag>`), the tag holding another package,
  the registry not reached or refusing the login, a test
  release's flag (it reads no project).
- `ship`, `promote` and `verify` print, besides the release line and its digest (not with
  `--json`), one line per shape the spec declares, saying what the release can install:
  `docker: installable`, `kubernetes: installable` (`kubernetes: no chart — k8s install
  refused` for a release carrying none), and for kairos `kairos: no OS bundle — vm create and VM
  upgrades refused` for a release carrying none, else one of `kairos: disks
  <formats>`, `kairos: no disks of its own — vm create boots <release>'s disks, then writes this
  release's OS`, `kairos: no disks — vm create refused; a ship of <v> with them publishes them
  (stowage ship --disks --channel <channel> --revision N, from a tree at <v>)` (N the same
  revision on a mutable channel, the next on an immutable one, whose published releases take no
  new artifact), or, for a kairos shape with no `disk_formats`, `kairos: no disk_formats — the OS
  bundle alone, which upgrades a VM; vm create refused`. Disks are published by a ship
  asked to (`--disks`), or by every ship when `shapes.kairos.disks` is `always`; a promotion
  publishes the disks of the release it promotes alone.
- `ship` refuses a version that `version.scheme`'s `month_guard` puts out of its month (`lint`
  only warns of it) unless the channel holds a release of it already — a ship resumed after the
  month's turn, or a later revision of a version out: `version.scheme month_guard: version V is
  not in the current month (Y.M, UTC): start a new month's series; not shipped`, before anything
  is built. `promote` re-tags a published release, whatever its month.

**A test release** (`--test-registry`, before or after the command): every command that opens the
project — `ship`, `plan`, `verify`, `releases`, `promote`, `yank`, `prune` — takes it as a
release for a test run, never the project's, without editing the spec:

- `--test-registry PREFIX` publishes to and reads from that registry prefix instead of
  `registry.prefix`; the release's installs pull from it. It is written as `registry.prefix`
  is (host[:port][/path], lower case, no scheme or trailing `/`; a registry's host alone, as
  `localhost:5000`, is one). The project's own prefix, however its host is spelt (case, a
  trailing dot, an IP address's forms, a port with leading zeros, the default ports 80 and 443
  — taken as one —, the loopback's names — `localhost`, `*.localhost`, 127.0.0.0/8, `::1` — and
  Docker Hub's other host names), is refused, and so is a prefix within
  it or holding it (`is the project's registry (registry.prefix P), or within it`): its
  repositories would be the project's. Only the spelling is read: another DNS name or address
  of the same registry (a second name its certificate covers) is not told, so give a registry —
  and an account (`--test-push`) — that cannot write the project's repositories. A port is 1 to
  65535. Each flag below is refused without `--test-registry`. Deleting (`prune`, an older disk
  set) uses the test registry's own API, never `registry.delete`'s.
- The registry's credentials are the run's, never the project's: `--test-push USER:ENV`
  publishes as USER with the password in `$ENV`, and `--test-pull USER:ENV` (or `none`) is the
  pull account the test release's installers carry. A project whose `registry.push` is a
  `token` refuses a test release without `--test-push` (its token would be sent to another
  registry), and one whose `registry.pull` is a `token` without `--test-pull` (its account would
  be baked into an installer published there), as is a `docker-config` push naming the
  project's own `config` directory; the publisher's default Docker config, read per registry
  host, is kept.
- `--test-key KEY` (a cosign private key file, `env://VAR` or a KMS URI) signs it, and
  `--test-public-key FILE` (a project file) is the one key its installs, charts and OS bundle
  trust — the project's `public_keys` are left out, so no install of the project trusts the run's
  key, and an install of the test release trusts no key of the project's. The two go together;
  a project that signs refuses a test release without them (never signed with the project's
  key), and refuses its own keys (any of `signing.keys`, or a copy of one) and its own `public_keys` as
  them (compared as keys, whatever their encoding; a project key that cannot be read refuses the
  test release); the public key must be a PEM public key (PKIX or PKCS#1, as installs read).
  Before a ship or promotion builds anything, and again before each signature and attestation,
  cosign derives the public key of `--test-key` (`cosign public-key`): one that is not
  `--test-public-key` is refused (`--test-key K is not the key of --test-public-key F: not
  signed`), so no form of the project's key — `env://`, a copy encrypted again, a key file
  replaced during the run — signs a test release. Interrupting the command stops that check too. An unsigned project's test release is signed
  with them when given.
- `--shapes docker,kubernetes,kairos` keeps only those of the project's shapes (`kairos` left
  out: no OS bundle or disk is built); one that leaves none is refused. A test release's disks
  are registered on no cloud (`cloud_publish` is left out).
- Each command prints first `test release: registry PREFIX[, signed with KEY, its installs
  trusting FILE alone], shapes …`. `lint` reads the spec as it is. `hook` refuses the flags: a
  commit ships the project's release.

**Ship on commit** (`hook`): a commit that moves the project's version publishes that release.

- `hook install` writes git's post-commit hook (where git looks: `.git/hooks/post-commit`, or
  `core.hooksPath` when set) as a script running `<this stowage's absolute path> -C <project,
  relative to the working tree's top level> [-f <spec>] hook post-commit [--channel C] [--disks]`
  (`--disks`: every release it ships publishes its disks). It
  replaces a hook only it wrote, and refuses another (printing the line to add to it). Run it
  again after moving the `stowage` binary or the project. A spec (`-f`) outside the repository, or
  not committed, is refused, here and by `hook post-commit`: the ship runs in a checkout of the
  commit. The spec's path, and the project's directory, are kept as written below the repository's
  top level when the commit records them so, a symbolic link on them followed as the commit
  records it (as its checkout follows it), not as the working tree holds it now; otherwise (a
  link the commit lacks, to a committed file or directory) the working tree's links resolve them.
  A link the commit records to nothing is not committed.
- `hook install --pre-commit` also writes git's pre-commit hook (`.git/hooks/pre-commit`, or under
  `core.hooksPath`), a script whose line is `[ ! -e <project>/stowage.yaml ] || <this stowage's
  absolute path> -C <project> lint || exit 1` (with `-f`: `[ ! -e <project> ] || [ ! -e <spec> ]
  || <stowage> -C <project> -f <spec> lint || exit 1`, paths relative to the working tree's top
  level): git refuses every commit while `lint` reports an error (or fails to run: a `stowage`
  the hook no longer finds fails the commit too), and prints its warnings (an allowance expired
  or ending within 30 days among them). Git shares the hook across every branch and worktree of
  the repository, so in a working tree without the project (an orphan branch, a commit before
  the spec existed) it does nothing and the commit proceeds. Where the project is, it runs on every
  commit, not only on a version bump: `lint` reads the working tree, not what the commit records, and an error it
  reports refuses every ship, so the commit that leaves one is the one to fix it in. `git commit
  --no-verify` skips it, as any pre-commit hook. The pre-commit hook carries its own marker:
  either hook replaces only a file it wrote itself, and refuses any other (printing the line to
  add to it), before writing either, so a refusal leaves both as they were (`wrote <file>` or
  `updated <file>` is printed for each written). `hook install` without the flag leaves a
  pre-commit hook as it is: delete the file to drop it.
- `hook post-commit` reads the version recorded by `HEAD` and by `HEAD~1` (from the commits, not
  the working tree; a version file the commit records as a link read through it, as a checkout
  reads it). It starts a ship only when `HEAD`'s version is later than `HEAD~1`'s by the
  version scheme, or `HEAD~1` records none (the first commit, a file added, a version the scheme
  refuses). It prints why it does not otherwise:
  - a rebase, merge, cherry-pick or revert in progress (`rebase-merge`, `rebase-apply`,
    `sequencer`, `CHERRY_PICK_HEAD` or `MERGE_HEAD` in the git directory);
  - `HEAD` is a merge commit or a cherry-pick (as the reflog records it);
  - `HEAD` amends a commit already at its version (that commit's ship was started; run
    `stowage ship` to publish the amended one); an amend that changes the version is a release;
  - no version bump, or a version that moved back;
  - `HEAD` records no version;
  - a `git-tag` or `command` version source: its version does not move with a commit (a tag comes
    after it), so such a project publishes with `stowage ship`.

  A version `HEAD` records that the scheme refuses is reported as an error, and so is one
  `month_guard` puts out of its month (no ship starts; a ship of a version the channel holds
  already is `stowage ship`'s), and so is a submodule the repository cannot check out (see the
  background run below). Every outcome exits 0: a commit never fails on its release.
- The ship publishes the disks (as `ship --disks`) when the hook was written with `--disks`, when
  the commit was made with `STOWAGE_SHIP_DISKS=1` (or `true`) in its environment, or when
  `shapes.kairos.disks` is `always` — so a project chooses its own cadence, a release at a time;
  the started line then ends `, with its disks`. A project with the kairos shape and
  `disk_formats` whose ship publishes none is told so on that line (`…, without disks (vm create of it refused unless the
  channel's disks boot it)`). The background run's log ends with the ship's summary, its shape
  lines included.
- The ship passes the project's audit gate (`audit`) as `stowage ship` does, scanning with the
  database `STOWAGE_AUDIT_DB` names in the commit's environment (else grype's, fetched); a refusal
  ends the background run's log, and no override is given: the publisher fixes the finding,
  allows it in `audit.allow`, or ships by hand with `--audit-override`.
- The ship runs in the background, in a session of its own with no input, and `hook post-commit`
  returns at once, printing `follow: tail -f <log>`. The background run is `stowage -C <project>
  hook post-commit --channel C --ship <version> --commit <id> [--disks]` (`--ship` and `--commit`
  together), which can also be run by hand:
  - it takes `<git common dir>/stowage/ship.lock`, so one hook ship runs at a time per
    repository; a later one waits for it (its log says so);
  - it checks `<id>` out, detached, as a linked worktree at
    `<git common dir>/stowage/tree/<full id>` (removed when it ends, and replaced when a killed
    run left it, even locked; no other worktree is touched), and runs `stowage ship` there
    for the channel (`--channel`, by default the one with `latest: true`, else the first) at
    revision 1: the release is that commit, whatever the working tree holds or wherever `HEAD`
    moved meanwhile, and a file the commit does not record (untracked or ignored) is not in it —
    but an image's declared untracked files (`images.<key>.untracked`, the one exception): `hook
    post-commit` copies each the commit's spec declares from the working tree at the commit, byte
    for byte with its permission bits, into `<git common dir>/stowage/untracked/<full id>/`, whole
    or not at all (copied beside it, then renamed into place; with no file to take, an empty
    directory records it) (`stowage hook: untracked
    <path> taken for the ship`; a required one absent starts no ship: `images.<key>.untracked:
    <path> is required and absent from the working tree; <version> not shipped`), and the
    background run copies them into the checkout before the ship (`stowage hook: untracked <path>
    copied into the checkout`), refusing one the commit records (`untracked <path>: the commit
    records it, so the working tree's copy is not taken`) or a path through a directory the
    commit records as a link (`untracked <path>: the commit records <dir> as no directory`); they
    are removed once the ship succeeds, and kept when it fails, for its run by hand: `hook
    post-commit` run again for that commit ships those, never the working tree's, which may hold
    the next release's (`stowage hook: the untracked files taken at this commit's first run are
    shipped (<dir>; remove it to take the working tree's)`); a ship of a commit whose spec declares
    untracked files and that finds none staged (a ship of it published already) is refused, never
    made without them (`<version> is not shipped: no untracked files are staged for <id>, whose
    spec declares some (a ship of it published already, which removed them: …)`). Once a ship of it
    published, its files are removed: `hook post-commit` run at that commit again stages the
    working tree's anew, as at a first run, so to publish a commit again use `stowage ship` from a
    tree holding its files; a
    successful ship also removes those of a commit before it, or that the repository no longer
    has, staged more than 7 days before (a recent one's ship may still wait for the lock, and a
    later commit's stay), a failure there only warned (`stowage hook: warning: staged untracked
    files left in <dir>: …`), as the release stands. The spec those files are read from is the
    commit's, read through a link it records as a checkout reads it (a link leaving the
    repository is refused: `the spec at <id>: <path> at <id> is a symbolic link that leaves the
    repository or loops`; a spec the commit lacks, `the spec at <id>: <path> is not committed`); a file put
    there for the next release while this one's ship waits never reaches it;
    the repository's `post-checkout` hook runs for the checkout as for any, and its failure
    fails the ship; it refuses an `<id>` that is not a commit and a commit not at `<version>`;
  - each submodule the commit records under the project (a gitlink, named by the commit's
    `.gitmodules`) is checked out into the checkout at the commit it records, and each submodule
    that commit records in turn, recursively (`stowage hook: submodule <path> checked out at
    <id>`), before the untracked files are copied (so one a submodule's commit records is refused
    as any other). Each is read from the module git directory of the working tree the run is in
    (`<git dir>/modules/<name>`: `.git/modules/<name>` in the main worktree,
    `<git common dir>/worktrees/<worktree>/modules/<name>` in a linked one, where `git submodule
    update` run in it keeps them; a nested one's under its parent's `modules/`), with the attributes and
    filters a checkout applies; nothing is fetched, and no repository's index, `HEAD`,
    configuration or worktree list changes. A submodule outside the project is not checked out.
    Each holds a `.git` file, as in a working tree (a build context must exclude it, as `lint`
    requires, `**/.git` covering them), which git refuses as an invalid gitfile: git run inside it
    never acts on the repository's module. The ship sees the tree `stowage ship` sees in a working
    tree whose submodules are checked out at the commit's. A submodule whose git directory is
    missing (`submodule <path>: its git directory <dir> is missing (git submodule update --init
    --recursive in <top> fetches it; a submodule holding its own .git directory: git submodule
    absorbgitdirs moves it there)`), one whose module lacks the commit recorded (`submodule
    <path>: <dir> does not hold its commit <id> (git submodule update --init --recursive in <top>
    fetches it)`; `<top>` is the working tree the run is in, the commit's), a gitlink the commit's `.gitmodules` names no submodule for, a name leaving
    `modules/` (empty, absolute or with a `..` component) and a path two names claim are refused:
    by `hook post-commit` at the commit (`…; <version> not shipped`, no ship started, nothing
    staged), and by the background run (`<version> is not shipped: …`);
  - a relative key of `signing.keys` is read from the project's own directory (an untracked key file is
    not in the checkout);
  - git runs, here and in the detection, without git's per-hook variables (`GIT_DIR`,
    `GIT_WORK_TREE`, `GIT_INDEX_FILE`, `GIT_PREFIX`), and the ship has the commit's environment
    otherwise (the registry credentials, the signing key).

  Each release's log is `<git common dir>/stowage/log/<name>-<tag>.log`, appended to by every run;
  nothing is written in the working tree. The hook needs a unix host.

**JSON output** (`--json`):

| Command | Output |
|---|---|
| `lint` | `{"findings": [{"severity", "where", "message"}], "accepted": [{"severity", "where", "message", "reason", "expires"}], "version"}`, errors first; `accepted` only when an acceptance in force took a warning |
| `plan` | `{"project_version", "revision", "channel", "nodes": [{"id", "kind", "deps", "inputs", "pinned", "converts", "reads_version"}]}` |
| `project-version` | `{"name", "project_version", "revision"}`, plus `"channel"` and `"tag"` with `--channel` |
| `changelog` | `[{"version", "text"}]` |
| `ship`, `verify`, `promote` | `{"digest", "manifest"}`; `ship` and `promote` also `"artifacts"`: what the release is made of, each `<repository>@<digest>` |
| `releases` | `[{"digest", "manifest"}]` |
| `resolve` | `{"format", "name", "release": {"version", "revision"}, "channel", "installer", "opentofu", "stowage_version", "signed_by", "yanked", "changelog"}` ([machine interface](machine-interface.md#stowage-resolve)) |
| `resolve --after` | `{"format", "name", "channel", "after", "releases": [{"version", "revision", "yanked", "changelog"}]}` ([machine interface](machine-interface.md#stowage-resolve---after)) |
| `capabilities` | `{"format", "stowage_version", "capabilities"}` ([machine interface](machine-interface.md#stowage-capabilities)) |
| `fetch` | `{"format", "name", "release": {"version", "revision"}, "channel", "opentofu", "dir", "signed_by", "yanked"}` ([machine interface](machine-interface.md#stowage-fetch)) |

The release manifest (artifact type `application/vnd.stowage.release.v1+json`) holds:

- `schemaVersion` (2; a manifest of another schema is refused), `name`, `short_name` (the installer is `<short_name>-stow`), `project_version`, `revision`, `channel`, `tag`, `date`;
- `release_seq`: the channel's publication number, never reused;
- `inputs`: the release's inputs digest;
- `scheme`: the provider and its config, so a consumer orders releases without the spec;
- `needs` (left out when empty): the features a reader of the manifest must have, sorted — the
  `stowage` command, an installer reading another release (`updates`, `upgrade --version`), a
  mirror. Every reader decodes `schemaVersion`, `needs` and `stowage_version` first, leniently,
  and refuses a release needing a feature it lacks before it reads the rest (exit 3: `the release
  needs <features>, which this Stowage does not read (Stowage <stowage_version> published it)`,
  fix `read it with Stowage <stowage_version> or later: its stowage command, or the release's own
  installer`; only a name of the feature form, at most 8 of them, and a version of a release's
  form are repeated: the envelope is read before any signature). `ship`, `promote`, `yank` and
  `prune` meeting one in the repository fail, never pass over it (its `release_seq` counts): `<tag>:
  the release needs …: move stowage.lock to the Stowage that reads it (stowage lock --update)`.
  `ship` writes it from what the release holds; a Stowage adds a feature to it with the change an
  older reader would misread. This Stowage writes none;
- `stowage_version`: the `stowage` that published it, the version `stowage.lock` pins;
- `artifacts`:
  - `images`: each image's digest, keyed by the spec's image key, plus `front` (the front
    Stowage builds);
  - `configs` and `manifests`: each image's linux/amd64 config and manifest digests;
  - `installer`: the installer image's digest: its index, which pins each platform's image (see
    "The installer image" below);
  - `chart` (a project with the `kubernetes` shape): `{repository, version, digest}`, the chart's
    repository under the prefix (`charts/<name>-<channel>`), its version (`0.<release_seq>.0`)
    and its manifest digest;
  - `os` and `disks` (a project with the `kairos` shape): the OS bundle's digest, and each disk
    image's digest by format (a format this `stowage` does not know is kept, not refused, when its
    name is 1 to 16 lowercase letters, digits, `.`, `_` or `-`);
- `changelog.project`: the version's changelog section;
- `yanked`: `{reason, date}`, or `null`.

These fields are frozen: every `<short>-stow` reads the manifest strictly, so a field it did not
know would make it refuse the release, and an install it made could not upgrade to it. What a later
Stowage records beside them is an annotation of the release artifact (its OCI manifest, which the
release's signature covers), which an earlier installer ignores:

- `dev.stowage.opentofu` (a project that declares `opentofu`): the OpenTofu package's digest, at
  `<prefix>/<name>-opentofu` under the release's tag; absent otherwise.

**Registry layout**, under `registry.prefix`:

| Repository | Tags |
|---|---|
| `<name>-<key>` | each image (built, or mirrored from a pinned `ref`) by the release tag |
| `<name>-front` | the front, built by Stowage, by the release tag |
| `<name>-backup` | the backup runner, built by Stowage (a `docker` or `kairos` shape with a `pg-age-rclone` or `volumes-age-rclone` backup), by the release tag |
| `<name>-chown` | the volume helper, built by Stowage (a `docker` or `kairos` shape with a `data.volumes` entry of a `uid`), by the release tag |
| `<name>-audit` | the vulnerability scanner a signing release carries (grype, built from its source by ship), by the release tag |
| `<name>-installer` | the installer image (an index of one image per platform), by the release tag, and `:latest` |
| `<name>-os` | the Kairos OS bundle (an image), by the release tag |
| `<name>-disk` | each disk image by `<tag>-<format>` (one disk set per channel), and `latest-<format>` |
| `<name>-opentofu` | the OpenTofu package (an OpenTofu module package, `opentofu`), by the release tag; never `latest` |
| `charts/<name>-<channel>` | the channel's Helm charts (OCI), each by its version `0.<release_seq>.0`. The release manifests are the channel's offer: a yank deletes nothing, so the repository's highest version may be a yanked release's — install the version a release names (`--version`), never the latest |
| `<name>-release` | the release tag; `:<channel>` (the channel pointer) |
| `<name>-release-seq` | `:<channel>`: the last sequence number claimed, written before the release so a number is never reused, even after a prune or a failure |

**The installer image** (`<prefix>/<name>-installer`), as a client without Docker reads it:

- It is an OCI image index (`application/vnd.oci.image.index.v1+json`), the release manifest's
  `artifacts.installer` digest, tagged with the release tag (and `:latest` on the channel that
  sets latest). It lists one image (`application/vnd.oci.image.manifest.v1+json`) per platform,
  in this order: `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64` (no Windows yet);
  each entry's `platform` names its `os` and `architecture`, and the image's config says the same.
- Each image has one layer (`application/vnd.oci.image.layer.v1.tar+gzip`) holding one regular
  file at its root, `<short>-stow` (mode 0755): that platform's static `<short>-stow`, followed by
  the release's payload (a tar of the release manifest less its installer digest and yank, the
  runtime spec, the compose file, the trusted keys, the pull account and, for a Docker shape, each
  image's linux/amd64 config as `images/<image>.json`, the bytes the manifest's `configs` names; then the tar's length as
  8 bytes, big-endian; then `STOWAGE-PAYLOAD1`). The config's entrypoint is `/<short>-stow`, its
  command `script`, its label `org.opencontainers.image.version` the release tag.
- To verify an image: check the release manifest `<prefix>/<name>-release:<tag>` against the
  project's `public_keys` (a cosign signature, as installs check it); it names the index by
  digest, the index each image by digest, the image its layer. Each image and the index also
  carry a signature of their own and an SBOM attestation (the index's is its linux/amd64
  image's), so one image checks alone: `cosign verify --key <public key>
  --insecure-ignore-tlog=true <prefix>/<name>-installer@<the image's digest>` (adding
  `--signature-digest-algorithm sha384` for a P-384 key, `sha512` for P-521).
- The darwin images are unproven on macOS until they run there: each is Go's ad-hoc
  (linker-signed) Mach-O with the payload appended after the range its code signature covers,
  which Stowage's tests check by structure alone (no Mac runs them; `codesign --verify --strict`
  rejects such a file); until a run on a Mac proves them, the linux images are the proven ones.
- To run it: write the file out, make it executable, run it. `<short>-stow script` prints the
  bootstrap script (the file inside a shell script), what `docker run --rm <installer image>`
  prints. On any of the four platforms it runs the verbs of an operator's machine: `script`,
  `describe`, the `k8s` verbs, the `vm` verbs (`vm seed`, `vm truenas …`, `vm vsphere power`, `vm host-key`, `vm kit
  …`) and `mirror`.
- Which image a target uses: an install runs on linux/amd64 alone, which the release's images
  are built for. `docker run` takes the image of the Docker host's platform, so an arm64 host gets
  the linux/arm64 one, whose every other verb refuses (exit 3): `this installer is the
  linux/arm64 build: <name> installs on linux/amd64 hosts alone (its images are built for it);
  here it runs script, describe, k8s, vm, mirror alone`, naming `docker run --rm --platform
  linux/amd64 <installer image> > <name>.sh`. `upgrade --version` (and `k8s upgrade --version`,
  from an operator's machine) fetches the image of the platform the running `<short>-stow` is
  on, and is refused when the index has none, naming the ones it has (`… has no image for
  <platform> (it has …)`). An installer image a `stowage` before 0.40.0 published is one
  linux/amd64 image: from a machine of another platform (a darwin operator's `k8s upgrade
  --version <old>`), `upgrade --version` refuses it (exit 3): `the installer of <name> <version>
  (<tag>) has none for this machine, <os>/<arch> (one a stowage before 0.40.0 published is a
  linux/amd64 image alone): <ref> is a linux/amd64 image, not <os>/<arch>: …`, with the fix `run
  the same command from a linux/amd64 machine: every installer image has its executable`. On a
  linux/amd64 machine the same release's installer runs. The OS bundle carries the linux/amd64 one. A Kubernetes Job that runs
  the installer image (the provision hook, a handoff) runs its linux/amd64 image by digest
  (`<prefix>/<name>-installer@<that image's digest>`), read from the index when the Job is
  planned.
- An installer image a `stowage` before 0.40.0 published is one linux/amd64 image of the same
  shape, which every reader above takes as it is for linux/amd64 (another platform's fetch is
  refused, as above).

On the publisher's machine:

- builds use `~/.cache/stowage/build`;
- each build loads a temporary local tag `stowage-build/<name>-<key>:<id>-<random>` (`<id>`: the
  start of its inputs digest; the front's key is `front`, the OS bundle's `os`), its own even when
  two ships build the same inputs at once, removed afterwards;
- the OS bundle's build context goes to `~/.cache/stowage/os` and the disks to
  `~/.cache/stowage/disks`, each removed after the ship; both are refused on a tmpfs or ramfs
  (`XDG_CACHE_HOME` moves them), and the disks need about 15 GB while they are made;
- the disks leave a local image `stowage-disktools:<16 hex>` (qemu-img, built from a Debian base
  pinned by digest), and pull the pinned auroraboot image;
- signing uses `~/.cache/stowage/sign`, and syft's private Docker config `~/.cache/stowage/sbom`,
  removed after each call; `audit` keeps grype's database in `~/.cache/stowage/grype`.

Publishing commands read `registry.push` (for `token`, the password from the named environment
variable); `verify` and `releases` read with `registry.pull` only. A `token` pull account is baked
into every installer: `ship` and `promote` read its password from the named variable in the
publisher's environment and refuse without it (the account is read-only, near-public by design;
its password is one of the installer's inputs, so rotating it is a new revision). The installer
`<short>-stow` is embedded in the `stowage` binary that `make build` makes, built for each platform
of the installer image and gzip-compressed beside its sha256 and its size (a plain `go build` has none and
cannot publish, nor can a build missing a platform); the executables are the installer's inputs
too (the OS bundle's, the linux/amd64 one alone), each by the sha256 its build recorded, so `plan`
decompresses none. `ship` and `promote` decompress each before anything is built and refuse one
whose size or sha256 is not the recorded one (`the <os>/<arch> installer: its executable is …
bytes, and the build recorded …` or `… its executable's sha256 is …, and the build recorded …`,
each ending `: rebuild stowage (make build)`). So `ship` and `promote` refuse
a `stowage` other than the version `stowage.lock` pins, or a project without the file: moving the
pin (`stowage lock --update`) is a reviewed change, and the release it publishes next carries the
new installer and front (a version already on an immutable channel needs a new `--revision`). A registry is reached over
HTTPS; plain HTTP is allowed to a loopback registry only.

With `registry.pull: { provider: none }`, every install reads the registry anonymously, so `ship`
and `promote` stop a release an install could not read. A registry may create every new repository
private (ghcr does, and no API makes a container package public). The run is checked three times;
each refusal names `registry.pull is none, so every install reads <prefix> anonymously, and
<repositories> refuse an anonymous read`, what makes them readable (made public once, in the
package's settings, or an account given to `registry.pull`), then `ship again`:
- before anything is built: each repository the release writes that already holds tags (read with
  the publisher's account) must list them anonymously;
- after the images are pushed by digest, before the OS bundle and its disks: each image must
  answer an anonymous read of its digest (a repository the push just created). The images were
  pushed untagged, so the next run builds them again (Docker's cache makes that quick);
- after the release is written, before a channel points at it: every artifact it records (images,
  bundle, disks, the channel's chart, the OpenTofu package, the installer, the release manifest) must answer an anonymous
  read of its digest. The release is published, no channel points at it yet, and a run of the same
  inputs once they are public carries on and moves the channel.

Publishing builds with `docker buildx build --load` on the local engine, for `linux/amd64` (the
platform is part of an image's inputs). An image Stowage supplies builds its final stage, the only
one that installs packages from a distribution's archive, without the build cache
(`--no-cache-filter image`), so each build takes the packages the archive holds then: the OS
bundle, built for every release, the front and the backup runner each time they are built (a
`stowage` with another recipe; until then a release re-tags them as below). The scanner and the
volume helper install nothing: their files come from their pinned bases. A project's images keep
the cache. `STOWAGE_RECIPE_CACHE=day` in the publisher's environment (a hook ship: the commit's)
takes that stage from the build cache for the rest of the UTC day instead: the build declares
`ARG STOWAGE_RECIPE_DAY` at the top of the stage and sets it to the day (`YYYY-MM-DD`), so builds
of one day share the stage's layers and the first build of the next day installs from the archive
again; a release built so carries the archive's state of the day's first build. The OS bundle's
recipe puts what a release changes last (its version, its images, `<short>-stow`), so a project's
next release that day takes every step before them, kairos-init's init stage among them, from the
cache; another project's shares them up to the first file named after the project, before the
init stage, whose initrd carries such files. `fresh` (or
unset, or empty) is the default; another value refuses `ship` before anything
(`STOWAGE_RECIPE_CACHE: "<value>" is no recipe cache: fresh (the default) or day`; only `ship`
builds, so no other command reads the variable), and under `day` a recipe whose last `FROM` line
does not name its `image` stage refuses its build. Each step of the stage runs
with `STOWAGE_RECIPE_DAY` in its environment, and the image's history records it. The steps that
install Kairos and Docker in the OS bundle read only `shapes.kairos.base` and `kairos_init`, so
the projects a host ships that day with the same pins share them. What `ship` does, in order:

1. every image is planned before anything is written: a tag already carrying the same inputs
   digest (annotation `dev.stowage.inputs`) is kept, an image with those inputs under another
   release's tag is re-tagged, the rest is built; a pinned upstream image is mirrored into
   `<prefix>/<name>-<key>` by digest; builds and mirrors are pushed by digest before any tag
   moves, so a failed build leaves every tag as it was. The front is one of these images
   (`image/front` in `plan`): Caddy 2.11.9 with the Cloudflare DNS plugin and the layer4 app (caddy-l4, which terminates an L4 route's TLS), built from a
   Dockerfile embedded in `stowage` (bases pinned by digest; it needs network access to download
   Caddy's Go modules), whose bytes and the platform are its only inputs, so it is built once
   and re-tagged by every later release until a `stowage` with another recipe publishes. It is
   signed, verified, promoted, yanked and pruned with the images;
2. on an immutable channel, a tag holding other inputs is refused before any write — publish a
   new `--revision`. A release built again with other inputs is refused naming what differs:
   `<name> <tag> is already published on the immutable channel <channel> with other inputs
   (<node>: <field>, …; …); publish a new revision (--revision N)`, each node of the build whose
   inputs differ (`installer`, `os-bundle`, `image/<key>`, `chart`, `disks`, `opentofu`) with the fields of
   its digest that do (`changelog`, `spec`, `lock`, `pull`, `file` for its files, a dependency's
   node id, …), a node `new` or `gone`, and the release's own fields when no node differs. It
   reads the annotation `dev.stowage.node-inputs` every ship records on the release manifest's
   artifact (each node's inputs digest and the digest of each field, JSON; the signature covers
   it, and no install reads it); a release published without it is refused naming nothing more;
3. with the `kubernetes` shape, the chart is packaged (see the chart contract below) at version
   `0.<release_seq>.0` with `appVersion` the project version, and pushed to
   `<prefix>/charts/<name>-<channel>` by digest and signed; its version tag moves once the
   release manifest naming it is written (step 6), so a publication that fails leaves no chart
   version. It has no timestamp, so the same release makes the same digest (a re-ship rewrites
   nothing, and puts back a lost tag); on an immutable channel, a published release whose chart
   would now differ (or that has none) is refused before any write — publish a new `--revision`.
   A mutable release rebuilt with new content gets a new number, so a new chart version. On a
   mutable channel, after a ship that completes and after every `prune`, each chart version tag
   (`0.<N>.0`) that neither a release manifest of the channel nor its pointer names is deleted —
   a replaced build's, or one a stopped run left. Other tags of the repository (a signature's, one
   added by hand) are left. When a manifest of the release repository cannot be read (another
   artifact, a newer format), nothing is deleted. A failure is a warning; the next ship or prune
   retries. An immutable channel's chart repository is never swept;
4. with the `kairos` shape, the OS bundle (and, with `--disks`, its disks — see the Kairos contract
   below and "Disk sets" after this list) are kept, re-tagged or built after the images are in
   the registry and before any tag moves: built ones are pushed by digest and signed, and the
   tags `<prefix>/<name>-os:<tag>` and `<prefix>/<name>-disk:<tag>-<format>` move with the
   images'. A failure leaves every tag as it was (a bundle built before a disk failed is built
   again by the next ship). On an immutable channel, a published release whose bundle or a disk
   would now differ is refused — publish a new `--revision`.
   **The OpenTofu package** (a project that declares `opentofu`, see the spec key): kept when
   `<prefix>/<name>-opentofu:<tag>` already holds a package of its inputs digest (its packaged files,
   their modes, its `modules` references and how a package is made — nothing of the release, so
   a promotion re-tags it, building nothing), re-tagged from a release of the same inputs, else
   built: `opentofu.dir`'s files (less what is never packaged), its roots checked as `lint`
   checks them, each `opentofu.modules` entry pulled by its digest with the Docker client's
   login (as a pinned upstream image is) and vendored at `modules/<name>/`, written as one
   deterministic zip (entries in path order, fixed dates, mode 0644 or 0755, no directory
   entries: the same files make the same digest) and pushed by digest as OpenTofu's module
   package — an OCI image manifest of artifact type `application/vnd.opentofu.modulepkg`, the
   empty config `application/vnd.oci.empty.v1+json` and one `archive/zip` layer, the format
   OpenTofu 1.10 and later reads from an `oci://` module source — annotated with its inputs
   digest, and signed. Its tag moves with the images' once the audit gate passed (it carries no
   SBOM, and the audit does not scan it). On an immutable channel, a published release whose
   package would now differ (or that has none) is refused: `opentofu: <name> <tag> is published
   on the immutable channel <channel> with the package <digest or none>, and it would now differ;
   publish a new revision (--revision N)`; a promotion whose tree makes another package is
   refused: `opentofu: no published package has these inputs (…); the tree differs from the
   release being promoted`;
   a published release whose image is gone from the registry is refused on an immutable channel
   before any write (`… one of its images is gone: image <k>: … no such manifest; publish a new
   revision (--revision N)`), but one mirrored from upstream, read there and put back; a mutable
   channel builds it again;
5. the installer image `<prefix>/<name>-installer:<tag>` is made: an OCI index of one image per
   platform (linux/amd64, linux/arm64, darwin/amd64, darwin/arm64), each holding one file,
   `<short>-stow` built for that platform, with the release appended (the manifest less its own
   installer digest and yank, the compose file, the runtime spec, the trusted keys, the pull
   account); its default command prints the bootstrap script (see "The installer image" below).
   It has no timestamp, so the same release makes the same digest (a re-ship rewrites nothing,
   and puts back a lost tag); it is pushed by digest with its images, each image and the index
   signed, then tagged;
6. the release manifest, naming the installer, the chart, the OS bundle and the disks (the
   OpenTofu package in its artifact's `dev.stowage.opentofu` annotation), is pushed to
   `<prefix>/<name>-release:<tag>`, verified, and only then the channel pointer
   `<prefix>/<name>-release:<channel>` moves — never backwards to an earlier release, never to
   a yanked one. On the channel with `latest: true` the installer's `:latest` follows the pointer
   (a yank or prune moves it back, or removes it with the last release) and each disk's
   `latest-<format>` follows the channel's disk set (a format the set has none of loses its tag,
   a format only a newer `stowage` makes included);
   `verify` of that channel compares their digests with the pointer's and the set's. On a
   registry that deletes no tag alone (ghcr), a floating tag with nothing to offer is retired
   instead of removed: moved onto a small artifact of type
   `application/vnd.stowage.retired.v1+json`, which every reader (`ship`, `verify`, the installer,
   a mirror, the VM's upgrades) takes for absent, and the ship logs `… retired: the registry
   deletes no tag alone`. A retired tag holds
   no image or disk (its one blob is `{}`): nothing is on offer under it. Once the registry
   deletes tags alone, the next ship deletes it;
7. a ship that published disks, once the pointer is on its release, records them as the channel's
   disk set (`<prefix>/<name>-disk:set-<channel>`, an artifact of type
   `application/vnd.stowage.disk-set.v1+json`: `{channel, release, stowage_version, disks}`,
   signed), moves each `latest-<format>` to them (on the channel moving latest), then removes,
   with their signatures, the disks the channel's releases name (their own, or the set they
   boot) that no channel's set holds: the registry then holds one disk set per channel. The set's
   record it replaced stays, tagged `held-<digest>`, until the next ship that publishes disks, for a
   `vm create` reading it meanwhile. Only
   disks a release manifest of the channel names are removed, so a ship running on another
   channel never loses the disks it is pushing; a disk no release names (a failed ship's) is left.
   A release shipped while its channel points at a later one publishes its disks and leaves the
   channel's set as it is. A failure here comes after the release is out: `ship`
   prints the release, then `stowage: <tag> is published; the cleanup of the older disk sets
   failed: …`, and exits `3`, so the release is not shipped again (the next ship with `--disks`
   cleans up).

**Disk sets** (`--disks`). A disk set is several GB, while most releases only move the OS bundle
and the images, so `ship` publishes the kairos shape's disks, and registers `cloud_publish`'s
images, only when given `--disks` (or `STOWAGE_SHIP_DISKS=1` or `true` in its environment). A
release shipped without it publishes no disk, says so in one line, and records in its manifest
the disk set its installs boot (`boot_disks`): the channel's, the disks of the newest release (by
release number) that published disks, as its record holds it; `vm create` of it boots that set, and the VM's first boot
takes the release's own OS bundle before it installs (see `vm create`). A ship, yank or prune
that publishes no disk never moves, rewrites or deletes a disk tag. A release shipped again with
the same inputs keeps the disks it published while they are there, and records them as they
were once a newer set replaced them (`--disks` makes them again); `verify` checks a release's
disks while they are its channel's set (and the ship that publishes them). A promotion publishes
the disks the release it promotes published, while they are there. A yank or a prune never
moves a channel's set: a yank leaves the channel booting the yanked release's disks until a ship
publishes disks. `prune` deletes the disks a pruned release boots by digest, but those a release
left names (kept whole) and a channel's set — of another channel's it deletes the release's tag
alone, where the registry deletes a tag alone. Removing a tag never
relies on a registry deleting a tag: one that refuses has the manifest deleted by digest when no
other tag holds it, through `registry.delete` (`oci`: the distribution API, the default;
`github`: GitHub's packages API, for ghcr, whose distribution API deletes nothing — the token
needs `delete:packages`; a workflow's own token, its repository the role Admin on the package).

**A disk's push** goes up in chunks (the OCI distribution API's chunked upload, 1 to 64 MiB each but
the last, raised to the `OCI-Chunk-Min-Length` a registry answers, sized to about a minute at the
rate the last one went and halved after a failure). A 413 to a chunk, or a 416 to any but the first
chunk of a disk's upload (below), is read for how far the upload got: in its own `Range`, else by
asking the registry (whose answer from a page it redirects to tells nothing: ghcr.io's). An upload it no longer
knows is lost (below), one further on goes on from there, one behind is retried from there.
Otherwise — the upload still at the last byte acknowledged (ghcr.io caps a chunk at 4 MiB and
answers 416), or a 413 or 416 it cannot tell — the chunk's size was refused: the chunk is halved
(at once, or after the wait below when the registry could not tell), said in the log (`the registry
refuses a chunk of <size>; chunks of at most <size> from now`), and no later chunk to that
registry in the same run (the other disks of a `ship` included) is larger, unless the registry's
own minimum is. After 4 chunks taken whole at that ceiling, it rises halfway back to the
smallest chunk refused (logged `the registry took 4 chunks of <size>; chunks of up to <size> from
now`) while that gap is over the least chunk: a refusal that was transient costs the run little, and
under the registry's cap the ceiling settles a little below it. The smallest chunk refused so is
retried, 3 times at most at one offset, once this disk's upload had a whole chunk that large
acknowledged (a last chunk shorter than the least is such a chunk); before that, or refused a
fourth time, the disk goes up in one stream. A registry whose 416 names in its `Range` the bytes it holds (ghcr.io) takes small
chunks alone, a round trip each: when the chunk refused is larger than what was sent so far, the disk goes up in one
request with no range instead, logged `in one request`, as do the run's later disks to that registry.
Once such a request fails (a cut, a stall, any refusal but one of the push), the disk is sent by chunks from the first
byte, logged `again by chunks, from the first byte`, and the run's later ones by chunks too: from there a
failure resumes, as below. A 413 or 416 naming a refusal of
the push (`DENIED`, `SIZE_INVALID`, …) fails it at once. After a failure (a dropped or stalled
connection, a 5xx, a 408 or 429, a 413 to any other request, with `Retry-After` not read) it waits
(2 s, doubled up to a minute) and goes on from the last byte the registry acknowledged, asking it
how far it got. A registry that lost the upload (a 404, a 416 it no longer knows the upload after, a
status claiming bytes never sent, or a 400 `BLOB_UPLOAD_*`, which Docker Distribution answers to an
upload resumed after a chunk cut short; one that cannot tell how far it got keeps the last offset
acknowledged) is asked again whether it holds the blob, then gets a new upload, from the first byte,
said in the log. Once every byte is up, the commit's answer is awaited for 2 minutes plus a second
per 20 MiB of the disk (a registry verifying or moving a large blob; in one stream too), and the 5 minutes below count
from the commit's start. A push with no byte acknowledged for 5 minutes fails, naming the disk (its file and
digest); so does, at once, a refusal no retry changes: a credential (401, 403), the repository
(`NAME_UNKNOWN`, `NAME_INVALID`, `DENIED`), a registry that takes no push (405, `UNSUPPORTED`), the
digest or size, or any other 400. Between chunks and during the one request, every 30 s at most, the push logs its progress to
stderr (bytes sent, of the total, and the rate since its upload began), and each retry with its
cause. A registry that refuses the first chunk of a disk's upload, before any was acknowledged (400,
405, 416 or 501), or that lost the upload 4 times, gets the disk in one stream, as any other blob.
An upload given up (lost, failed, or replaced by the one stream) is deleted, unless it holds every
byte: its commit may be under way.

**Signing** (`signing: [{ provider: cosign-key, keys: […], public_keys: [...] }]`): every image, chart,
OS bundle, disk image, OpenTofu package, installer (its index and each of its images) and release manifest is signed
by digest before its tag moves, with the `cosign` CLI (v3, on
`PATH`, or `STOWAGE_COSIGN`); a key whose signature a digest already carries does not sign it
again, and a digest one of the keys has not signed is signed by that key, whichever release
published it (a signature the check does not read — past the 64 newest referrers, or behind
one listed and not served — counts as not made: the key signs again, its new signature read
first). A key that attests an SBOM attests the one already attested on the digest, by a key of
`keys` or of `public_keys`, and a new one only when there is none.
Each new signature, and each new SBOM attestation, is read back before the tag moves; a registry
that serves it (or its manifest) some seconds after the write (read-after-write lag) is read
again after 1, 2, 4, 8, 15 and 30 s, a minute in all, while the read answers as such a registry
does (no signature or attestation yet, a manifest or blob not found, 429 or 5xx, a connection
that failed or timed out); any other answer (an account refused, a certificate not trusted, a key
that cannot be read) stops the ship at once. Still none after the minute: `signed <digest>, and the registry still serves no signature
by each signing key after 1m0s: the registry may not serve it yet (run the ship again)` (an
attestation: `attested the SBOM of <digest>, and the registry still serves no attestation by
each signing key after 1m0s: …`); another failure: `… its signature could not be read back[ after <time waited>]: …`
(`… its attestation could not be read back …`).
`keys` lists the private keys, each a file (relative to the project root), `env://VAR` or a
KMS/Vault URI (a key listed twice, an empty one or a scalar is refused; the one-key `key:` of
earlier releases is refused with its fix: `cosign-key: key is now keys, a list (every key in it
signs every artifact): keys: [K]`); an encrypted key file reads its password from
`COSIGN_PASSWORD`, so the encrypted files of one project share it. Every key signs (and attests)
every artifact, in the order listed; a failure with one names it when there are several
(`signing key K: cosign sign: …`). A command that writes (`ship`, `promote`, `yank`, `prune`, …)
first derives each key's public key with `cosign public-key` and refuses one that is not in
`public_keys`, before it reads or writes anything: `signing.keys: K is not the private key of any
of signing.public_keys, so installs would not trust what it signs: list its public key there
(cosign public-key --key K)`. Signatures are OCI referrers (sigstore bundles),
read from the registry's referrers API or, on a registry without one (the GitHub Container
Registry), its tag fallback, where a referrer listed under its config's type or none is read
and judged by its own manifest. A check reads at most 64 of a digest's referrers, newest first by
the annotations cosign writes on each (`dev.sigstore.bundle.predicateType`,
`org.opencontainers.image.created`): a referrer annotated with another predicate (an SBOM's
attestation) is no signature and is neither read nor counted, and those carrying no predicate
annotation (another tool's) come after the annotated ones, in the registry's order; one dated
more than an hour past the clock sorts as undated, after the dated ones; more referrers than
that are not read: a check finding a trusted signature among the 64 read passes, and one finding
none answers `cannot check signatures: none of the newest 64 of N read is by a trusted key, and
the others were not read` (`64 of N` when some were undated) — a failure to check, never "unsigned",
so an install never passes over such a release for an older one (an SBOM's read alike: `cannot
read its attestations: …`); and the
annotations only order what is read: each signature is still verified. A stored key's signature is in no transparency log: the trust anchor is `public_keys`, PEM files in the project that every
install carries (list old + new while rotating: see "Signing keys" below). `verify` — and every fallback of the channel
pointer — requires a signature by one of them, checked in-process (the bundle's signature by the
key, over the artifact's own digest; cosign is needed only to sign). A signature that cannot be
read is an error, never "unsigned". cosign gets the registry credentials in a private
Docker config for one call, never on its command line, and a key file as the command first read
it (a 0600 copy in that call's private directory, `$XDG_CACHE_HOME/stowage/sign/cosign-*`, removed
when the call ends), so a key file changed during a run signs nothing. A run killed during a call
leaves that directory, its Docker config and key copy in it: remove it; signing is refused for a registry that
cosign could reach over plain HTTP (a private IP or `*.localhost`, loopback excepted): name it by
DNS. A manifest read (a release manifest, a signature, an artifact) whose content does not hash to
the digest the registry gives is refused.

**Signing with a release workflow, no key** (`cosign-keyless`). A project released by a GitHub
Actions workflow can sign with that workflow's identity: no private key exists anywhere, and
installs trust the workflow in place of a public key.

```yaml
signing:
  - provider: cosign-keyless
    issuer: https://token.actions.githubusercontent.com   # GitHub's, the one taken
    repository: acme/notes            # <owner>/<name>
    repository_id: 123456789          # gh api repos/acme/notes --jq .id
    owner_id: 1234567                 # gh api repos/acme/notes --jq .owner.id
    workflow: release.yml             # the file in .github/workflows that runs `stowage ship`
    tag: "v{v}"                       # the git tag of a release, {v} its version
```

Every key is required. For each signature Stowage makes an ephemeral P-384 key, has Sigstore's
certificate authority (Fulcio) certify it for the job's identity token, signs with SHA-384, has
the signature timestamped and logged in Sigstore's public transparency log (Rekor v2), checks the
result as an install does, and attaches it as cosign does (a sigstore bundle, an OCI referrer);
SBOMs, VEX and audit gate records are attested the same way. The `cosign` CLI is not used. **The
log is public and permanent**: anyone can read each certificate — the repository's name and ids, the workflow, the
tag, the commit, the run — with a hash of what was signed (no artifact's name, registry, digest or
content, and no SBOM), for a private repository too.

An install takes such a signature when its certificate was issued for exactly this: the issuer,
the repository by name and by both numeric ids (a repository or an owner deleted and made again
under the same name has others), the workflow file at a tag of the form `tag`, the run on that same tag (a branch that
calls the workflow signs nothing taken), started by a
pushed tag or by hand (`workflow_dispatch`) on a runner of GitHub's own. A release manifest is taken from the
tag of its own version alone: `1.4.0` signed from `v1.4.0`, its revision 2 from `v1.4.0-r2` (`-r<N>`
from revision 2). It is checked offline but for the registry: the certificate, its transparency
proof, the timestamp and the log's proof are in the signature.

`ship`, `promote` and `yank` sign, so they run in a job of that workflow, on the release's tag,
with `permissions: id-token: write`. A signature Sigstore fails to make is tried again three times over
under a minute, then the command fails: run it again, it signs what is missing. While Sigstore is down nothing
is released, nor yanked. They are refused before anything is built or written:
outside such a job (`signing's cosign-keyless signs in a GitHub Actions job alone, with
`` `permissions: id-token: write` ``: this run has no workflow identity`), or in one whose signatures no install would take, naming what differs
(`this run's signatures would not be trusted: it is on the tag v1.4.1, and this release is signed
from v1.4.0`). `prune` signs nothing and needs no such job; `verify` and `releases` neither. To yank a release, start the workflow by hand on its tag. A
test release (`--test-key`) is signed with the run's own key wherever it runs.
Projects released any other way keep `cosign-key`.

*Sigstore's root.* The certificates and logs are trusted through Sigstore's own root, which each
Stowage carries. Sigstore changes it from time to time; so an install older than such a change
still upgrades, a signing run reads the current root from Sigstore (`tuf-repo-cdn.sigstore.dev`) and attaches the signed way
to it beside each signature (an OCI referrer of type
`application/vnd.stowage.sigstore-root.v1+json`), which an install takes only when Sigstore's
offline root keys signed it, from the root it carries, never an older one. Mirrors carry it as every
referrer. Installs never contact Sigstore.

*To move between a key and a workflow*, overlap them, as two keys do ("Signing keys" below): ship
releases that list both providers — each artifact is signed by the key and by the workflow, so an install trusting either
takes them, and it then trusts both — until no install runs a release before the overlap; then
drop the one that leaves. The overlap's releases are shipped from the workflow, which then holds the
key too (`env://VAR` from a secret of the job).

To check by hand, release 1.4.0's installer, the command `ship` and `promote` print (`Check the installer: …`, or
after the keys' `  or, by the release workflow: …`):

```bash
cosign verify --certificate-identity https://github.com/acme/notes/.github/workflows/release.yml@refs/tags/v1.4.0 \
  --certificate-github-workflow-ref refs/tags/v1.4.0 \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com <prefix>/<name>-installer@sha256:…
```

Give the ref too: without it cosign also takes a run on a branch that called the workflow at the tag, which installs refuse. The
repository's numeric ids are checked by installs alone.

**A release by a GitHub workflow** (`stowage workflow`). It writes two workflows in the repository's
`.github/workflows`, for a project that signs with `cosign-keyless` alone and publishes to `ghcr.io`:

- the one `cosign-keyless` names (`release.yml`): a pushed release tag builds, signs and publishes the
  release; started by hand on a release's tag it does it again (`release`), publishes the release
  on another channel (`promote`) or withdraws it (`yank`);
- `verify-<name>-releases.yml`: each Monday, and by hand, it verifies every release not yanked.

```bash
stowage lock && stowage workflow      # with the release of stowage the jobs are to run
git add .github stowage.lock && git commit -m "release workflow"
git tag v1.4.0 && git push origin main v1.4.0
```

`--channel C` is the channel a pushed tag publishes on (default as `ship`'s). `--since YYYY-MM-DD` has the weekly
workflow list the releases published before that day, and not verify them: a project that moved from a key to
the workflow gives the day of its first release signed by the workflow, as nothing it still trusts signed those
before. `--check` writes nothing and fails when the files are not what it would write (their first line names the
flags they were written with). Run it again when an image, the OS bundle or a disk
format is added or removed, and after `stowage lock --update`: the files hold the version and
SHA-256 of the `stowage` that wrote them, which the jobs download from Stowage's GitHub release and hold to it: the
command reads that release's `SHA256SUMS` on github.com, and refuses to run from any executable but its
`stowage-linux-amd64`. A file it did not write, or wrote for another spec of the repository, is never replaced;
two projects of one repository name two workflows in `cosign-keyless`. A spec given with `-f` is given to every job. A version's revision 2 is released from the tag `v1.4.0-r2`.

What each job may do:

| Job | Runs the project's code | Token |
|---|---|---|
| `tag` (the tag is on the default branch) | no | reads the code |
| `release` (lint; the version, which must be the tag's, and the changelog), one per image, `os-bundle`, one per disk format | yes | reads the code and the packages |
| `inspect` (SBOMs, `govulncheck`), `verify` (the release read back) | no | the same |
| `approve` (in the environment `release`: a reviewer's approval, when it has some) | no | none |
| `publish`, `promote`, `yank`, once approved | no | writes the packages and signs |

No secret is set but `registry.pull`'s password when it is not `none`: give it as a repository secret
named as its `token_env`. `registry.push` is a `token` whose `token_env` receives the job's own
`GITHUB_TOKEN`; `registry.delete: { provider: github }` is required and takes the same one: ghcr deletes nothing otherwise, and a yank or a new set of disks does. A release published whose cleanup failed (`ship`'s exit 3) is a warning of the run, not a failure. Every action is pinned by commit.
A disk's job wrote about 17 GB for a small project (measured 2026-12-26, 69 GB left free), more than the 14 GB GitHub promises on its runners.
The disks are made by every tag's push with `shapes.kairos.disks: always`; else by the pushes made while the
repository variable `STOWAGE_DISKS` is `true` (`gh variable set STOWAGE_DISKS --body true`, before the tag is pushed), or by starting
the workflow by hand with `disks` (the variable, set on the repository and not on the environment, is for pushed tags alone). A release out without disks on an immutable channel stays without: set the variable and push its next revision's tag. In a public repository `publish` and `promote` add GitHub's build provenance to each
artifact (`gh attestation verify oci://<artifact>@sha256:… --repo <owner>/<name>`): it is never what an install checks.
One release or promotion of a project runs at a time, those started meanwhile wait their turn (up to 100): one that waits for a
reviewer's approval holds the others until it is approved, rejected or cancelled. A yank waits only for one that is
publishing, never for another's approval. A job failed after its approval and run again asks for none. A yank while the next release is being built may stop that one before it publishes (it counted on what the yanked one
published): run every job of it again, or yank first and push the tag after.
A failed run is run again from its failed jobs, within 3 days (what the jobs hand over is kept that long), or whole
from the same tag (every job: after 3 days, or once another release of the project was published or yanked since): what is published already is not made again.

Set up once, in the repository's settings:

1. *A tag ruleset* on the form of the release tags, creation, update and deletion restricted to those who
   may release: whoever can push such a tag releases, and keyless signing adds no other check.
2. *The environment `release`*, limited to those tags, with required reviewers if a person is to approve each
   release, promotion and yank. GitHub makes it with no rule at the first run otherwise.
3. *Packages first pushed by hand* each give the repository the role Admin ("Manage Actions access" in the
   package's settings): Write is enough to publish, and GitHub lets only Admin delete the versions `registry.delete: github` removes
   (older disks). A package the workflow itself creates gives it. Every ship checks its account may write each repository before it builds or
   writes, and names those that refuse. With `registry.pull: none` each new package is made public once.

`stowage workflow` refuses a project such a workflow cannot release, naming the key: a `cosign-key` beside
(during a move from a key to the workflow, ship from a job of your own that holds the key), another registry
than ghcr.io, `version.scheme: command`. The images of `cloud_publish` are not registered by it: no cloud's setting is given to a job.
It replaces neither Authenticode nor Apple's signing and notarization, which stay the project's with its own keys.

*Untracked files* (`images.<key>.untracked`: a binary another machine makes, a macOS runner's) come from a workflow of the
project's own, `.github/workflows/untracked-<name>.yml` (`name` the spec's), which the release calls with a read-only token. It is
`on: workflow_call`, uploads one artifact named `untracked` holding each file at its path from the project's directory,
and has an output `sha256` of `<sha256>  <path>` lines, ` executable` after the path of a file the image is to get
with that mode; each file is taken for the SHA-256 given there. It runs for a promotion too, which is refused unless
it makes the same files again: start `release` on the tag with the other channel instead.
When it makes no file (each `required: false`), its output is empty and it uploads no artifact.

**A release made by several jobs** (`stowage build`, `stowage inspect`, `stowage ship --parts`), which that
workflow runs, and any other CI may. `ship` builds, signs and publishes in one process; split, no project code runs where
the registry can be written or a release signed, and each job has a runner's disk to itself:

```bash
stowage build release --out parts          # prints: release sha256:…
stowage build image/api --out parts --parts got --expect release=sha256:…
stowage build os-bundle --out parts --parts got --expect release=sha256:… --expect image/api=sha256:…
stowage build disk/qcow2 --out parts --parts got --expect release=sha256:… --expect os-bundle=sha256:…
stowage inspect --out parts --parts got --expect …   # when the project signs
stowage ship --parts got --expect release=sha256:… --expect image/api=sha256:… --expect inspect=sha256:…
```

- `build NODE…` writes a *part* per node, a directory of `--out` named as the node with `-` for `/`
  (`image-api`), and nothing to the registry. The nodes are `release` (runs lint, then records the
  version, the changelog, `--channel` and `--revision`), `image/<name>` for each image built
  (not one pinned by `ref`), `os-bundle` and `disk/<format>`; one run may build several, each reading
  those it needs. Each part made is a line of standard output,
  `NODE DIGEST`; an artifact the registry already holds for these inputs makes no part and no line. The log is on standard
  error. A part already in `--out` is refused.
- `build release --tag TAG` refuses a git tag that is not the one `cosign-keyless` releases this version from,
  and takes the revision from it (`v1.4.0-r2`: 2), in place of `--revision`.
- `inspect` makes the part `inspect`: the SBOM of each image and of the OS bundle that has none
  attested yet, and what `govulncheck` says of their Go programs. It needs the parts of every image and of the OS bundle.
- `ship --parts DIR` publishes the parts: it builds nothing, reads no built content for an SBOM, runs
  no lint and none of the project's programs. `version.scheme: command` is refused. The
  installer, the chart, the OpenTofu package and the audit gate are still this job's. Disks are
  published when `--disks` is given or a `disk/…` part is.
- `promote --parts DIR --expect release=… --expect inspect=… --to C` promotes the release the part `release` names (`inspect`
  when the project signs, made of that release alone: it gives the audit gate its VEX), with no `<version>`,
  `--from` nor `--revision`, and runs none of the project's programs either.
- `--parts DIR` holds parts, one directory each, and `--expect NODE=DIGEST` (repeatable) names each
  by the digest its job printed; `NODE=` says that the job made none. Carry the digests apart from the
  directories, where no other job can change them (a GitHub job's outputs): a part whose content differs in any
  file, one not expected, one expected and missing, and one made by another version of Stowage are refused, as is an empty `--parts`.
- Every job works from the same commit, with the same untracked files, the same `registry.pull` account (its
  variable set in each job: the account is part of the installer; `build` and `inspect` refuse to start without it), and the same channel and
  revision. Given the part `release`, each command takes the version, changelog, channel and revision from it, and
  refuses `--channel` and `--revision`; `ship` and `promote` need it. A part made of other inputs is refused, and one
  missing is named with the job to run again, before anything is written.
- `build` and `inspect` read the registry with `registry.push`'s account, which a read-only token
  serves. Neither needs a signing key nor a workflow identity.

**Signing keys.** A key is ECDSA P-256, P-384 or P-521; make a new one on P-384 (CNSA 1.0's
curve). `lint` refuses a key of another kind and warns of a P-256 key in `public_keys`, naming the
move below. `cosign generate-key-pair` makes P-256 alone, so make the key with OpenSSL and import it:

```bash
openssl ecparam -name secp384r1 -genkey -noout | openssl pkcs8 -topk8 -nocrypt -out release.pem
cosign import-key-pair --key release.pem --output-key-prefix keys/release-2027   # asks for COSIGN_PASSWORD
shred -u release.pem      # keys/release-2027.key is the encrypted private key; commit keys/release-2027.pub
```

cosign signs with the hash of the key's curve (SHA-384 for P-384, SHA-512 for P-521) but its
`verify` and `verify-attestation` check SHA-256 unless told, and refuse the signature: a hand
check of a P-384 key's signature adds `--signature-digest-algorithm sha384` (`sha512` for P-521),
as every check Stowage prints does. Installs and `verify` need nothing: they take the curve's hash.

To move to another key (a P-256 key to P-384, or a key to retire), add it, never swap it:

1. Ship a release whose `keys` and `public_keys` list the old and the new key: both sign it,
   and its installer trusts both (the overlap). An install trusting only the old key crosses it.
2. Ship while installs may still run a release before the overlap with both keys still listed:
   each release is signed by both, so such an install crosses any of them.
3. Once no install runs a release before the overlap, ship one listing the new key alone, in
   both lists.

A ship signs each artifact it publishes, and attests its SBOM, with each key that has not, an
artifact reused from an earlier release (an image left unchanged) included, so every artifact of
a release carries a signature and an SBOM attestation by each key it lists, a re-run after a
failure between two keys included. A P-256 key stays valid as long as it is listed. After step 3, an install that
still runs a release before the overlap is refused the new key's release, and the refusal names
the latest release signed by a key it trusts as the one to upgrade to first (below): keep those
releases published (not yanked, retired or pruned) and in every mirror (`mirror export` of them)
while such an install may exist. Without one, a VM has no way across, and a Docker or Kubernetes
install crosses only by running the new release's installer directly (`upgrade --dir D`, `k8s
upgrade` without `--version`), checked by hand first with the new public key.

**Installs verify** the release manifest of every release they read from a registry — `upgrade
--version` and `updates` on Docker and on Kubernetes, the VM's `updates` and `upgrade` — before anything of it
is fetched: it must carry a signature by a key the install's own release trusts (Docker: the
kept `<dir>/<short>-stow`'s, or the `<short>-stow` run's only when the kept one carries none; the VM:
its OS's `<short>-stow`'s; Kubernetes: the `<short>-stow` run's — not the release's
`stowage.publicKeys` value, which `--values` can override, but narrowed to the keys that value
lists when it lists any: a key a later release dropped is not trusted again, and with none left
the run is refused), or it is refused: `<name> V (revision N, <tag>) is not signed by a
key this install trusts: refused`; when the channel holds a release after the one the install runs,
before the one asked, signed by a key it trusts and with the shape's artifact (its installer, and on
Kubernetes its chart, or the VM's OS bundle), the latest of them among the 32 latest versions from the one the install runs to the one asked (its release the one `upgrade --version` would
take: the version's latest revision signed by a trusted key, not yanked; on the VM, not one it went
back from by `rollback` or a failed health gate) is named after it (`; <name>
V (revision N) is the latest release on <channel> after the one the install runs that a key it
trusts signs: upgrade to it first (if the project changed its signing key, a release listing the
old and the new key is the one to cross)`), and the fix is that shape's upgrade to it, then the
command again: ``run `<dir>/<short>-stow upgrade --version V --dir <dir>` first, then this command
again`` (Docker), ``run `sudo <short>-stow upgrade --version V [--channel C]` over SSH first, then this
command again once the VM boots into it`` (the VM, on the channel asked: `--channel` when the
command gave one), ``run
`<short>-stow k8s upgrade --namespace N --release R [--kube-context C] --version V` [(with this
command's --image-registry and --registry-ca, which it pulls from)] first, then this command again
with the installer of <name> V (revision N), `docker run --rm <prefix>/<name>-installer@sha256:… >
<name>.sh` `` (Kubernetes, whose trust is the installer run's keys narrowed to the release's: the
overlap's installer carries the next key). On Docker and Kubernetes, `updates` with another `--channel` than the one the install follows
names none (`upgrade --version` reads the followed one alone). On Kubernetes, when the release lists a key the installer run does
not carry and that installer is not the release's own, the refusal says so first (`; release R in N lists K signer(s), a public key or a release workflow, this <short>-stow
does not trust: run the installer of <name> V (revision N)[, `docker run --rm <prefix>/<name>-installer@sha256:…
> <name>.sh`], which trusts those the release was installed with`, fix `run the installer of the
release it runs[, `docker run …`], with the same arguments`; the command when the release records
its installer for the release it runs, read from the registry this command reads);
`--kube-context` is given again when the command had it, and the parenthesis is added when it had
`--image-registry`. Its manifest pins every digest the upgrade pulls (installer,
images, chart, OS bundle), each by digest. An install whose release carries no key (its project
does not sign) checks nothing; one that carries keys never accepts an unsigned release. The
first install trusts the installer the operator runs; check it before running it with
`cosign verify --key <public key> --insecure-ignore-tlog=true <prefix>/<name>-installer:<tag>`
(with `--signature-digest-algorithm sha384` for a P-384 key, `sha512` for P-521).
`ship` and `promote` end their report (not with `--json`) with the release's installer by digest,
which a tag cannot move: `Check the installer: cosign verify --key <public key>
--insecure-ignore-tlog=true <prefix>/<name>-installer@sha256:…` (`--key <public key>
--signature-digest-algorithm sha384` for a P-384 key, `sha512` for P-521; a key file that is not
a PEM `PUBLIC KEY` is named instead: `Check the installer with the project's public key:
signing.public_keys: …`), the first of `public_keys` (a
test release's `--test-public-key`), from the project's root, then `  or, with another key: …` for
each other one, as a key `public_keys` lists may sign nothing (one kept for installs that
still trust it alone, while `keys` holds its successor) (or, for a project that does not
sign, `Not signed (no signing): an install trusts whatever the registry serves.`), then `Then:
docker run --rm <prefix>/<name>-installer@sha256:… > <name>.sh`.
Among a version's revisions, `upgrade --version` takes the latest one signed by a trusted key: one
pushed without the key is passed over, its yank not believed; one whose signatures cannot be read
stops it (an older revision never stands in for it). When the latest is not signed, the others are
checked eight at a time and judged in the same order, the latest first. Each revision passed over
is logged (`passed over: …`). `updates` (every shape) and the VM's `upgrade` without a version refuse a channel pointer on a
yanked release, or on a publication its tag no longer holds (`the channel C's pointer names T,
which its tag no longer holds`). A signature only counts as one made
by `cosign sign` (an attestation the key made over the same digest does not), checked with the
hash cosign uses for the key type.

**SBOMs.** A project that signs gives each image of a release (its own, the mirrored ones and
Stowage's), each image of its installer, its OS bundle and each disk an SBOM: an SPDX 2.3 JSON document made by syft
(`docker.io/anchore/syft:v1.58.0`, pinned by digest, run on the local engine on the host network,
reading the image from the registry with the push account), attached with `cosign attest --type
spdxjson` signed by the release key as an in-toto attestation (predicate type
`https://spdx.dev/Document`), stored as a sigstore bundle referrer of the artifact's digest, as the
signatures are. An image is read for linux/amd64 (an index's image for it), an installer's image for
its own platform (syft's `--platform`). A disk's is its bundle's, attested on the disk (`attested
the SBOM of <ref> (its bundle's)`), with no scan of its own; the installer index carries its
linux/amd64 image's (`attested the SBOM of <ref> (its linux/amd64 image's)`). `ship` and `promote` log `attested the SBOM of <ref>` for each one made; an
artifact that already carries one by a trusted key is left (a re-ship makes none, an SBOM deleted
from the registry is made again), and one made is read back before the release is written. The
SBOM of a digest is made once: a later syft makes no new one, and a digest that already carries
one (a pulled image's included) keeps it, so a document added to a built image is merged when the
image is next built (a new digest). An attestation never counts as a
signature.

**VEX.** A project that signs also gives each of those artifacts whose SBOM lists a Go program
(the files its Go modules were found in, by the sha256 the SBOM records) a VEX: an OpenVEX v0.2.0
document of what govulncheck (golang.org/x/vuln v1.11.0, run inside `stowage`, in binary mode)
finds linked in each program of the code the Go vulnerability database names vulnerable,
attached with `cosign attest --type openvex` by each signing key (predicate type
`https://openvex.dev/ns`, the document of the `https://openvex.dev/ns/v0.2.0` context), as the
SBOM is. A statement per program, vulnerability and
module: `affected` (with `update <module> to <version>`, or `no fixed version of <module> is
published`) when one of the vulnerable functions is in the program, `not_affected` with the
justification `vulnerable_code_not_present` when only its module is, or its package without
them, and when the database names the module but govulncheck finds the vulnerability nowhere in
the program (its versions or platforms are not the program's: a Windows-only flaw in a Linux
program) — only for a module govulncheck matched against the database (a finding of it at least:
it matches none of a module whose version it cannot read, `(devel)`, or that the program replaces
with another path, of which nothing is said); a finding is the module's that owns its package (the longest module path holding it),
so the same program and database make the same statements; its product is the artifact's package URL with the program's path
(`pkg:oci/<name>@sha256%3A…?repository_url=…#usr/bin/runc`), its subcomponent the module's
(`pkg:golang/golang.org/x/net@v0.55.0`), its vulnerability the database's id with its aliases
(CVE, GHSA); the document's time is when the database was last modified. A VEX is made of an
artifact only when each of its programs was judged: one govulncheck cannot judge (not found in
the image, its content not the sha256 the SBOM names, govulncheck failing) makes none this ship
(`vex: <ref> <path>: …: no VEX is made of it`), so the newest VEX of the artifact stays its last
whole one; the database failing to answer one judgement (an error, or no answer in 90 seconds:
reading the program and its extract are not bounded) stops the judging for the ship (`vex: <ref>
<path>: the Go vulnerability database could not be read (<database>): …: no VEX is made of it,
nor of any artifact after it`), which goes on without them; and
a program whose symbol table was stripped is judged affected by every vulnerability of its
modules (govulncheck's own rule): nothing that is not judged is said not affected. Unlike an
SBOM, a VEX ages: every `ship` and `promote` judges each artifact of the release again, before
its audit gate, unchanged ones included, and attests a new VEX by each signing key whose own
newest VEX of the artifact makes other statements, or none (`attested the VEX of <ref>`: a key
added since attests it at the next ship); what govulncheck needs
of a program is kept in `~/.cache/stowage/govulncheck` by the program's sha256, so a program is
read from the registry once. A disk carries its bundle's VEX. The gate applies the VEX this
ship judged, never one attested before it: a program this ship could not judge counts, whatever
an earlier VEX said of it. govulncheck reads the Go
vulnerability database at https://vuln.go.dev, or the one `STOWAGE_GOVULN_DB` names (an
`https://` or `file://` URL, govulncheck's `-db`). An audit reads the newest VEX by a trusted key
of each artifact, beside its SBOM. A signing release also carries the scanner `<short>-stow audit` runs: grype v0.124.0,
built by `ship` (`image audit: build`) from grype's source with Go 1.27.5 and the modules raised
past a published vulnerability (a recipe embedded in `stowage`, its base pinned by digest, the
binary and the CA certificates on an empty image, laid out as grype's own image), published as the
image `audit` (`<prefix>/<name>-audit`), signed and attested as every image, and found again by its
inputs by a later ship. Every image Stowage builds for itself is an OCI image, which a registry
taking OCI manifests alone (zot's default) takes — a project's own pinned image
(`images.<key>.ref`) is mirrored as is, a Docker v2 one needing a registry that takes those (zot:
`http.compat: ["docker2s2"]`). No OS bundle preloads the scanner: `mirror
export` carries it and the SBOMs to a site without internet, where an operator's `<short>-stow
audit` pulls it. `stowage sbom export` and `<short>-stow sbom export` write the verified SBOMs as
files for other tools. **An image's own SBOM documents are merged**: syft runs with its SBOM cataloger
and without its kernel cataloger (`--select-catalogers +sbom-cataloger,-linux-kernel-cataloger`),
so each SBOM document found anywhere in an image, a base image's included, adds its packages, with
their purls and CPEs, to the image's SBOM, which `audit` scans and `sbom export` writes, and no
SBOM lists a kernel (`linux-kernel`) or its modules: an OS bundle's kernel is its distribution's
packages (`linux-image-*`, `linux-modules-*`), scanned by their own versions, which carry the
fixes the distribution backports. A document is a file named `*.cdx`, `*.cdx.*`, `*.spdx`, `*.spdx.*`,
`*.bom`, `*.bom.*`, `bom`, `*.sbom`, `*.sbom.*`, `sbom` or `*.syft.json`, in CycloneDX (JSON or XML),
SPDX (JSON or tag-value) or syft JSON; a file of such a name that is none is skipped. The convention
for an app's: `/usr/share/sbom/<name>.cdx.json`. A package a document names that a cataloger also
found is listed twice, and so are its findings. An app ships a document for what no scanner
sees in its image: the scripts a front bundles (from the bundler's own list of the modules it
bundled: `cyclonedx-npm --omit dev` misses a dependency a bundle takes from the development tree),
vendored C, a downloaded binary. What syft reads by itself needs none: a distribution's package
database, `node_modules` with its lock file, Python's installed packages, Go binaries, Rust binaries
built with `cargo auditable build`, ELF and Windows PE alike (plain `cargo build` records no crates). To check an SBOM by hand (adding `--signature-digest-algorithm sha384` for a P-384 key, `sha512` for P-521): `cosign verify-attestation --key <public key> --type spdxjson
--insecure-ignore-tlog=true <prefix>/<name>-<key>@sha256:… | jq -r .payload | base64 -d | jq
.predicate`.

Run one publisher at a time per project (in CI, one concurrency group): a registry offers no
compare-and-swap.

`promote` re-tags a published release onto another channel without building (the OS bundle, its
disks and the OpenTofu package name no channel, so they are re-tagged too); the tree must be
exactly what was published (same release inputs: images, compose, spec, changelog,
`stowage.lock`, and the same `stowage` and pull account password, which make the installer
and the front),
checked before anything is written. Re-shipping a yanked release fails: publish a new revision (the channel never moves forward to it; a pointer an interrupted yank left on it moves back). Image keys `release`,
`release-seq`, `os`, `disk`, `installer`, `opentofu`, `front`, `backup`, `chown` and `audit` are reserved for Stowage's own repositories. `yank` marks a release (its artifacts stay; on a registry that deletes no tag alone, the
manifest a retired pointer or `:latest` held is deleted once no other tag holds it, as below) and
moves the pointer back to the latest
release that is not yanked and verifies, removing it when none is left; a broken release can
always be yanked. `prune` deletes tags (the release's images, installer, chart, OS bundle,
OpenTofu package and disk tags first, its manifest last; disks as "Disk sets" says): a registry that deletes no tag
alone has a manifest deleted by digest through `registry.delete` when no other tag holds it; when
another does (the channel pointer, `:latest`, another release's tag of the same image), the tag is
retired as step 6 of `ship` says and logged `<tag> retired: the registry deletes no tag alone; its
content stays under <tags>`. Before it is retired, its content is tagged `held-<the digest's first
12 hex digits>` in the same repository (the installer's `:latest` content too, when `:latest` is
retired): the mark is the registry's record of it, so a run stopped part way loses nothing. A
`ship` or `yank` ends by deleting by digest the content the marks it made itself name that no
other tag holds any more (a failure there is a warning, `warning: held content not swept …`, the
marks staying); a `prune` ends by doing so for every mark in the release and installer
repositories and those it untagged, a stopped run's included (logged `<ref> deleted: no tag holds
it any more`, once per manifest; the mark goes with it). A `held-` tag never holds the content it
names, but a marked index still in the registry holds what it names. Content deleted by digest
that is an index (an installer's, a multi-platform image's) takes with it, after it, each
manifest it names that no other tag holds — directly, or through another index a tag holds, a
marked one the same run does not delete included —, each marked `held-` first, so a run stopped
between leaves them to the next sweep. Indexes go first, then what they named, judged once every
index of the run is gone: a manifest two deleted indexes name goes once, after both. A retired release tag is no release: `prune`, `verify`, installs
and mirrors skip it; it stays in the registry.

A mutable release shipped again over its tag whose earlier build had an image key, an installer or
an OS bundle or an OpenTofu package the new one lacks (a key, a shape or `opentofu` dropped from the spec) loses that tag (logged
`<tag> removed: release <tag> no longer has it`), as a prune would remove it, before the new
manifest is written: the content is marked `held-` first and deleted by the ship's sweep once
the new release is out and no other tag holds it. A ship stopped before the new manifest is
written leaves the old one, and its re-run drops them again; the dropped disk formats go with
the disk cleanup.

Global flags: `-C <dir>` project root (default `.`), `-f <file>` spec file (default
`<dir>/stowage.yaml`). Exit codes: `0` success, `1` failure or lint errors, `3` a release `ship`
or `promote` published whose disk cleanup failed. With `--json`, stdout
is one JSON document and nothing else; diagnostics go to stderr.
