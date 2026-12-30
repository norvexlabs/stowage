# Stowage — project rules

Generic packager + lifecycle for small container stacks (see [README.md](README.md)). The design is
[docs/DESIGN.md](docs/DESIGN.md); it is the spec, and code that departs from it updates it in the
same change.

## Docs — the audience defines what a doc may contain

| Doc | Audience | Contains |
|---|---|---|
| [README.md](README.md) | users and AI agents using Stowage on a project | what works, a quick start, status, every command and verb at a glance with a link to its reference, the docs index, repo map, how to build |
| docs/*.md but DESIGN.md (the reference, indexed in README's Documentation) | users and AI agents | the full reference: the guide, the publisher, the contracts `lint` enforces, the spec keys, each shape's installer, kits, extensions, the mirror, the machine interface, the test suites |
| [docs/DESIGN.md](docs/DESIGN.md) | contributors | format, versioning, build graph, registry, lifecycle matrix, phases, decisions |
| [CHANGELOG.md](CHANGELOG.md) | users | Stowage's own releases; the version source of the build |
| this file | contributors | rules and commit gates |
| [TODO.md](TODO.md) | contributors | pending features, MoSCoW for the first version (Must = parity), and what is blocked outside the repository; never a finding; a done item is deleted |

**README.md and the reference pages it links document every feature — nothing is discovered in
the code.** A user or an AI agent reading README.md and the docs/*.md pages it links (DESIGN.md
aside) knows everything Stowage does that they can see or rely on: every command, verb, flag, spec
key, lint rule, provider, contract, environment variable read or written, file or tag written,
default, refusal, and change of behaviour. README names every command and verb and links the page
that describes it; that page holds the full text. A change that adds or alters one updates that
page (and README when a command or verb is added) in the same commit; a feature missing from them
is a blocking defect for the review, like a bug. They state what and how to use it; the why goes
in DESIGN.

## Scope — the first version is parity

The first version does what an existing production deployment of this kind does today on its
three shapes, and nothing more. Every pending feature is sorted MoSCoW in [TODO.md](TODO.md):
**Must** = needed for parity; **Should / Could** = useful beyond parity, deferred unless cheap;
**Won't** = not in the first version. Decide the category yourself; do not ask.

**A finding is never deferred.** A bug, a wrong behaviour, a security hole, a race, a leftover of
a review, a message whose hint does not work, or a test that proves less than it claims is not a
feature: it is fixed in the slice that finds it (one found outside a slice opens the next one),
at its cause — the rule that let it exist: one helper where a rule was written twice, a lock where
two runs race, a refusal at decode or lint rather than at boot — and never written to TODO.md.
Only a finding blocked outside the repository (upstream, an account, hardware) is noted there,
under Blocked, with what unblocks it. Mutation-style checks are timeboxed (gate 4).

## Build — Docker only

The gates run in Docker only. The host's Go toolchain (kept at `GO_VERSION` for the editor's
language server) is for iteration: `go test ./internal/<pkg>` while working, never as a gate.

```bash
make check     # GATE: gofmt, go vet, staticcheck, govulncheck, go test -race (Dockerfile target checks)
make build     # ./bin/stowage — the bin target copies a marker from checks: no binary without green checks
make test      # fast iteration only; never the gate
make gate      # GATE 1: check, build, lint, then the suites the change needs (test/gate.sh); make gate-plan prints them
make tidy      # go.mod / go.sum
make fmt       # gofmt -w
make shell     # interactive toolchain container
```

Go version: `GO_VERSION` and its image's digest `GO_DIGEST`, in the Dockerfile alone (the Makefile
reads them there; a pair that does not match fails the build). Every image a build takes is pinned by
digest (`TestEveryBuildImageIsPinned`). Dev tools
(staticcheck, govulncheck) are `tool` directives in go.mod, run with `go tool`, so their versions are
pinned with the module — never `go install …@latest` in a build.

## Code navigation and edits — the LSP tool

- Navigate Go with the built-in `LSP` tool (gopls): `workspaceSymbol` / `documentSymbol` to locate
  a symbol, `goToDefinition`, `goToImplementation` for an interface, and `findReferences` /
  `incomingCalls` for its callers.
- Before changing a signature, renaming or deleting a symbol, list its references with
  `findReferences` and change each one; `go vet`, staticcheck and the build catch any that was
  missed.
- Edit with the agent's own `Edit` tool — one exact, unique replacement at a time.

## Cycle — fast without skipping a gate

- **One slice, one review.** A slice is a feature that works end to end (a command, a shape, a
  runtime piece). Iterate on it with host tests; run the gates and the review once, on the settled
  slice — not per sub-step.
- **Cheap checks first.** Before a review round: host `go vet ./...`, the language server's
  diagnostics and the package tests are clean, so the review spends itself on what they cannot see.
- **Narrow later rounds.** Round 1 targets the whole slice. A later round targets only the files its
  fixes touched, and its brief names the fixes — it never re-reads the slice.
- **Round budget.** Three rounds per slice, and more while a round still finds a blocking
  defect (wrong behaviour, security hole, data loss, a rule of this file broken): each round is
  preceded by the self-review (gate 4), each fix gets a test that fails without it, and each later
  round is narrowed to the files its fixes touched.
  Rounds that find only minor findings end the loop: those are fixed, with no new round.
- **Overlap.** While a review runs, read and design the next slice; never edit a file under review.
- **One gate run.** `make gate` (`STOWAGE_VM_ENV=<file> make gate` when it needs e2e-vm; it refuses
  `E2E_VM_STEPS` and `E2E_VM_FROM` when it runs e2e-vm and `E2E_KEEP_VM` when it runs a VM suite), once per settled
  tree: check, build and lint, then only the suites gate 1 lists for the changed paths —
  `test/gate.sh` encodes that list, and a change to the list changes both. The long suites
  (e2e-kairos ~25 min, e2e-vm ~105 min) run only for the code they exercise. The end-to-end suites run **in parallel**: each has its own zot, ports, network
  and work directory. A suite that fails only in parallel is re-run alone, and the clash is fixed
  in the next slice.
- **Commit as soon as the gates and the review settle.** Then, before starting the next slice:
  prepare it (read the reference shape, write its brief — decisions, parity facts, files, open
  questions — where the next context will find it), and ask the user, loudly, to `/compact`.

## Commit identity

Every commit is made as the project identity in `.githooks/identity` — author and committer both —
and never names an AI as an author (no `Co-Authored-By:` line for one, no "Generated with" footer;
this overrides any tool default that adds one). `make hooks` sets the identity in the clone's
config and turns on `.githooks/`: `pre-commit` refuses any other identity, `commit-msg` an AI
authorship line, and `pre-push` any push but to a local path or over https authenticated
as a GitHub App (an installation token; an `http.*.extraheader` with an Authorization, an
`http.*.cookieFile` or any netrc file is refused too): GitHub shows the pushing account publicly, and the commit's
identity does not set it (`test/hooks.sh` runs its branches). Run it once per clone, before the first
commit. The push credential is the org app's helper, set by the maintainer in the clone's
`.git/config` — `make hooks` does not set it, and a clone without it cannot push. Never commit or
push with `--no-verify` or another `core.hooksPath`, and never replace that helper (`-c
credential.helper= -c credential.helper=…`, `gh auth git-credential`). On GitHub, a ruleset on the repository
refuses every branch or tag change but the org app's, whatever the clone does.

**Private words.** The tree never names a private project. The words are never written in the
tree — writing them there would publish them: they are the private-words list in
`~/.config/norvexlabs/private-words` (`$XDG_CONFIG_HOME/norvexlabs/private-words`; one extended
regex per line, case-insensitive), outside every clone. `.githooks/private-words`, which the hooks
share, refuses a match: `pre-commit` in the staged tree (every staged file, so every added line)
and its paths, `commit-msg` in the message, `pre-push` in every pushed commit the remote's refs do
not hold (its changed files and their paths, its whole object: message, author, committer, a
merged tag), every tag object a pushed ref leads to, and every pushed ref name. It names a file by its
number in git's listing and a line by its number, never the word, the line or the path. A list that
cannot be read, or with a line that is not a valid regex, refuses; a clone without the list (or
with an empty one) is warned and passes: the maintainer's machine holds it. A CRLF list works;
paths are matched unquoted, case folds in C.UTF-8; a blob missing locally (a partial clone)
refuses. `test/hooks.sh` (run by
`test/gate.sh` after lint) proves its refusals and passes with a fake word.

## Commit gates

Commit straight to `main`. A docs-only commit (Markdown, no code, example or gate) runs no gate:
a self-review against the code it describes is enough. DESIGN's cryptography inventory is not
docs-only: a test reads it, so a change to it runs `make check`. Every other commit clears these, in order,
**before** `git commit`:

1. **`make check`** green, then **`make build`** and `./bin/stowage -C examples/<name> lint`
   reporting 0 errors for `minimal`, `full` and `stateless`.
   A change to the registry client, the release manifest or the publish commands also runs
   `make e2e` (real builds against zot) and it must print PASS. A change to the signature
   verifier (`internal/sigverify`, and `internal/identity`, what it trusts beside a key), which the publisher and every install use, runs every suite
   below, e2e-vm included (not e2e-full-vm: its VM machinery is e2e-vm's). A change to the installer
   (`internal/install`, `internal/kit`, `internal/payload`, `cmd/stowage-install`) runs `make smoke-install`. A
   change to either, to `internal/installerbin`, `internal/version` or `examples/minimal` runs
   `make e2e-docker` too (the lifecycle with the real binaries), and all but `examples/minimal`
   run `make e2e-full` (`examples/full`'s lifecycle on Docker), as does a change to
   `examples/full`, and `make e2e-stateless` (`examples/stateless`, a project without a database
   or a front, on Docker), as does a change to `examples/stateless`. A change that runs `make e2e`
   or `make e2e-docker`, or to `internal/helm`, runs `make e2e-k8s` too (the Kubernetes
   lifecycle on a kind cluster), and all but `examples/minimal` run `make e2e-full-k8s`
   (`examples/full`'s chart on kind), as does a change to `examples/full` (its compose file
   alone runs only e2e-full, its chart alone only e2e-full-k8s). A change to `internal/kairos`, to the OS bundle or disk code of
   `internal/publish` (`os.go`), to `internal/graph`'s OS keys or to `examples/minimal`'s
   `kairos` shape, to the VM's backup runner (`internal/backup`), or to the VM side of `internal/install` (`vm*.go` but `vmvsphere*.go`, `hostd*.go`, `seed*.go`), runs `make
   e2e-kairos` (the bundle and disks built for real, the bundle's `<short>-stow` run, ~25 min); a
   change to the cloud images' registration (`internal/cloud`, `internal/publish/cloud.go`,
   `internal/cli/cloud.go`) runs it as `STOWAGE_CLOUD_ENV=<file>
   make e2e-kairos`, which registers them on the test clouds the file sets up (the user's file,
   never in the tree). A change
   to `internal/truenas`, the TrueNAS steps (`vmtruenas*.go`), the seed (`vmseed*.go`), the verbs
   over SSH (`vmssh*.go`, `vmkit*.go`, `vmhostkey*.go`), `internal/install/tofu` and `vmtofu*.go`
   (a path not in the tree keeps its rule, as a `GATE_BASE` diff names it), `seed*.go`,
   the boot (`vm.go`), the host daemon, the backup runner, the OS bundle's files (its recipe's lists, `internal/kairos/kairos.go`, included), e2e-vm's OpenTofu root (`test/vm-truenas/`) or `test/vm.sh` runs `STOWAGE_VM_ENV=<file> make
   e2e-vm` too (a real VM on TrueNAS, an upgrade of it through a TLS mirror, `reset-db`, a schema baseline crossed by `reset-db --new-baseline --set`, `rollback`, a failed health gate's fallback, a backup, a second NIC attached by the suite's OpenTofu root and `network attach` and the network overrides' revert, handoff kits with a Docker install and a kind cluster beside it, a kit taken by `vm kit take` on a second VM the root made, ~105 min; the file is the user's, its path given at run time,
   never written in the tree); it runs beside the parallel suites (`e2e-kairos` among them: disk
   builds wait for one another on auroraboot's one container name) in one chain with `e2e-full-vm`, one TrueNAS VM
   at a time. A change to `examples/full`'s kairos
   shape (its `stowage.yaml`'s `shapes.kairos` block and its top-level `host` block, each compared
   whole: any of their keys, a module's or a package's entry included — not an input's or a route's `shapes:`, as the VM runs the Docker
   shape's install, which the short suites prove; the same test picks e2e-kairos for `examples/minimal`), `test/e2e-full-vm.sh`, `test/vm.sh` or `test/metal-truenas/` runs `STOWAGE_VM_ENV=<file> make
   e2e-full-vm` (`examples/full` on bare metal a TrueNAS VM plays: its installer ISO, install from a
   mirror, the hook, the app socket, the published CA; upgrade, rollback and the VM machinery
   itself are e2e-vm's), in that chain, as does a change to the disks' build
   (`internal/kairos/disks.go`, the installer ISO), the machine's creation and its seed
   (`vmcreate*.go`, `seed*.go`, `vmseed*.go`), and the TrueNAS steps the machine's root runs
   (`internal/truenas`, `vmtruenas*.go`). Each must
   print PASS. `make gate`
   runs exactly these, and also: the VM's creation, verbs and health gate (`vmcreate*.go`,
   `vmcli*.go`, `vmhealth*.go`) run e2e-vm; the vSphere step (`vmvsphere*.go`) runs smoke-install
   alone (the installer it is built into) and its client (`internal/vsphere`) none: no suite
   reaches a vCenter, `make check` runs both against the fake one (`internal/vsphere/vspheretest`); `test/libvirtd/` runs e2e-kairos (a path not in the tree keeps its rule, as a `GATE_BASE`
   diff names it); a test script runs its own suite (`test/lib.sh`,
   `pins.sh`, `sweep.sh`: e2e, e2e-docker, e2e-full, e2e-stateless, e2e-k8s, e2e-full-k8s); `go.mod`/`go.sum`
   run every suite but e2e-full-vm; `internal/flock` (every lock Stowage takes: the installs', the host
   daemon's, the scanner cache's) runs smoke-install, e2e, the lifecycle suites, e2e-kairos and
   e2e-vm; `internal/sbom` (the SBOMs, the scanner, the audits) runs
   e2e, the lifecycle suites (e2e-docker, e2e-full, e2e-stateless, e2e-k8s, e2e-full-k8s),
   e2e-kairos and e2e-vm, its `policy.go` (the release gate's allowances, `ship`'s alone) e2e,
   the lifecycle suites and e2e-full-vm (the one shipping `examples/full`'s OS bundle); `internal/tune` the lifecycle suites and e2e-vm, its `modules.go`
   e2e-full-vm alone, its `host.go`, `packages.go` (the firmware), `interfaces.go`, `ethtool.go` and `cores.go` e2e-full-vm too; `internal/install`'s `nftables*.go`, `ipvlan*.go` and `cpus*.go` (a service's table, address and cores) smoke-install, the lifecycle suites and e2e-full-vm (e2e-vm's project declares a kernel argument and a package); `internal/install/audit.go` smoke-install, the lifecycle suites and the VM's
   (e2e-kairos, e2e-vm);
   `internal/front` (the front every ship builds) e2e and the lifecycle suites; `internal/spec`,
   `internal/providers`, `internal/command`, `internal/chown` and `internal/ui` (read by the
   installer and the publisher) smoke-install, e2e and the lifecycle suites; the publisher's other packages
   (`internal/keyless`, `hook`, `lock`, `project`, `dockerfile`, `digest`, `changelog`, `gitcmd`, `tofupkg`) e2e and
   the lifecycle suites, as `internal/publish`; `internal/graph` (every ship's skip and re-tag
   decision) e2e, the lifecycle suites and e2e-kairos; `examples/full/audit-allow.yaml` e2e-full and
   e2e-full-k8s, and e2e-full-vm when an entry of artifact `os` or `"*"` changes; Stowage's own
   `audit-allow.yaml`, `test/selfaudit/`, `internal/publish/docker.go` (the recipe cache its builds share with `ship`) and the recipes of the images Stowage supplies
   (`internal/front`'s, `internal/backup`'s, `internal/chown`'s and `internal/sbom`'s `Dockerfile`) `make self-audit` after lint; `.github/workflows/`,
   `test/release.sh` and `test/release-notes.sh` (the release workflow's reading of CHANGELOG.md)
   `test/release.sh` after lint; `internal/lint`, `internal/workflow` (the GitHub workflows it writes: no suite runs them), `internal/testutil`, `docs/`, `.gitignore` and
   `test/gate.sh` none. A path no rule
   names refuses the gate until its rule is added, there and here;
   `Dockerfile`/`Makefile`/`.dockerignore` the suites but e2e-kairos, e2e-vm and e2e-full-vm; `.githooks/` and
   `test/hooks.sh` none, but `test/hooks.sh` runs after lint; `internal/install/gatewayinput*.go`
   (a Docker host's input table) smoke-install and the lifecycle suites, and it,
   `internal/install/testdata/input.nft` and `test/nft-input.sh` run `test/nft-input.sh` after
   lint (the generated table loaded with nft in a user namespace of its own and probed, no root,
   no Docker); a `_test.go` file none (`make
   check` runs it), but `smoke_test.go` runs smoke-install.
2. **Docs in sync**: README.md, the reference pages (docs/*.md), docs/DESIGN.md, CLAUDE.md describe what the tree does. Before
   committing, list what the diff makes visible to a user (commands, verbs, flags, keys, variables,
   files, tags, refusals) and check that README.md or the reference page it links names each one.
3. **CHANGELOG.md**: a user-facing line under the top `## [x.y.z]` (unreleased work accumulates in
   the top entry, undated; a dated top entry is released, and work after it opens a new top entry
   — see [Release](#release--only-a-pushed-tag-publishes)). No file or function names.
4. **Code review via the `code-review` skill** — the gate is that skill only, run with the change's
   paths as an explicit target (untracked files included): `/code-review <level> <path> …`.
   - Always a structured self-review first, before every round: for each hunk, the concrete failure
     ruled out (input/state → wrong result) — every step walked, not only the happy path: what if
     it fails right here, what state it leaves, what a re-run does then, what two overlapping runs
     do, whether each message or hint works when followed literally, and whether each refusal and
     branch has a test. Prefer the simplest rule (refuse, naming the exact fix) over recovery
     logic. **Sabotage every new check or test and watch it fail.** Fix what you find. Timeboxed:
     one sabotage pass, plus one re-run on the checks a fix touched; a check that survives its
     sabotage is fixed (it proves nothing as it is), and its fix sabotaged once. A slice reaching
     a fourth round is a sign this walk was skipped: do it on the whole slice before the next
     round.
   - Every change → `/code-review medium <paths>`; a complex change → `/code-review high <paths>`
     (one that touches a costly area listed below, or a concurrency, process or security boundary);
     never `xhigh` or above. Looped while a round finds a blocking defect (wrong behaviour, security
     hole, data loss, a rule of this file broken). Minor findings are fixed without a new round,
     never deferred (see [Scope](#scope--the-first-version-is-parity)).
     Take extra care in the self-review where a defect is costly: the registry client, signing or
     verification, credentials, the release manifest format, the build graph's skip/re-tag decision,
     a runtime piece that runs on an operator's host, a format version, or an edit to a gate (this
     file, the Makefile's `check`, the Dockerfile's checks stage, CI).
   - Re-run gate 1 after review fixes that touch code.
5. **Provider impact**: every fix or feature is checked against `terraform-provider-stowage`
   (`~/terraform-provider-stowage`, its `internal/installer` and its docs) before `git commit`:
   what the provider calls or reads — the machine interface ([docs/machine-interface.md](docs/machine-interface.md):
   `status`, `describe` and `updates --json`, the verbs' `--json`, the exit status), the flags it
   passes (`--set`, `--values`, `--ports`, `--dry-run`, `--json`, `--no-input`, `--registry`,
   `--address`, `--platform`, `--data`, `--yes`, `--after`, …), `vm seed --json`, kits — and what
   its docs promise its users. The commit message states it (`Provider: none`, or the impact). A
   change the provider must follow is made there too, with its test, before the Stowage release
   that ships it; a breaking change of the machine interface bumps `MachineFormat`; a feature the
   provider should expose is written to the provider's TODO.
   The same check covers the provider's two consumers, which follow each release as the provider
   does: `terraform-stowage-vm` (`~/terraform-stowage-vm`: the VM module, which reads `vm seed
   --json` through the provider and names the Stowage releases its inputs need) and
   `stowage-deploy` (`~/stowage-deploy`: it talks to a release only through the machine interface
   — `describe`, `status` and the verbs' `--json`, `handoffs` — and its tests' fake `<short>-stow`
   mirrors it). The commit message's line names their impact too (`Provider: none`, or the impact
   per repository); a change one of them must follow is made there before the release, with its
   own gates (its CLAUDE.md), and a feature either waits for is in stowage-deploy's TODO.

## Release — only a pushed tag publishes

A push to `main` runs CI (`ci.yml`) and never releases. `.github/workflows/release.yml` runs only
on a pushed `v*` tag. It publishes a public GitHub release, so a release is cut only when the user
asks for one:

1. A docs-only commit dates the top entry: `## [x.y.z]` → `## [x.y.z] - YYYY-MM-DD` (the version
   bumped per SemVer from the last release if it is not already). The Makefile's `VERSION` is that
   entry's version.
   Before it, the provider impact each commit since the last release stated (gate 5) is settled:
   none, or the provider's change made. Every suite `GATE_BASE=v<last release> make gate-plan` lists has printed PASS on
   the tree being released: a commit made "as is", with a suite deferred, is released only once
   that suite has run (a template that builds an image is proven by building it), unless the user
   waives it for a narrower proof, which the CHANGELOG entry's commit message names.
2. `git tag vx.y.z` on that commit, then `git push origin main vx.y.z`.
3. `gh run watch` the release run. It refuses a tag that is not on `main`, does not match the top
   entry's version or names an undated entry. A failed run is fixed on `main`, the tag moved to
   the fix (`git tag -f`, `git push -f origin vx.y.z`) while the release is still a draft or absent.
4. **After the release**, the provider and its two consumers are brought to it, each in its own
   repository and under its own gates, in this order:
   - `terraform-provider-stowage`: a release when it exposes something new (released only when the
     user asks, as here);
   - `terraform-stowage-vm`: its pin on the provider's latest release and its examples' lock
     checksums, its tests' and README's Stowage releases (a floor raised, an input the release
     makes unneeded dropped);
   - `stowage-deploy`: its fake `<short>-stow` and its readers against the release's machine
     interface (a new `format` refused until read), its docs' Stowage and provider versions, and
     its TODO's "Stowage additions": an item the release delivers is taken up (moved to the work
     it unblocks), never left listed.
   Neither consumer is pushed by this step: each publishes under its own rules.

## Code rules

- **Never panic** on input: return errors with context (`fmt.Errorf("image %s: %w", name, err)`).
  Errors name the spec key or `file:line` the user must fix.
- **Strict decoding everywhere**: `KnownFields(true)` on the spec, the lock and every provider
  config. A typo is an error, never a silent default.
- **The provider pattern is the only extension point**: a project-specific concern is
  `spec.Provider` decoded by its provider; a new concern gets built-in providers (a default where
  leaving the concern out is safe) plus `command`. Never special-case a project in core code.
- **The `command` contract is one contract**: JSON stdin/stdout, exit 0 / 2 (no answer = unknown,
  never negative) / other; bounded output and a timeout. Do not add a second calling convention.
- **Versions are opaque**: only a `version.Scheme` validates, orders or renders a version. Never
  parse, compare or sort versions or tags as strings anywhere else; consumers order releases by the
  scheme recorded in the manifest, never by tag.
- **A reader tests named features, never versions**: every Stowage tool that reads a release (the
  operator's `stowage`, each installer, the provider, stowage-deploy) offers the features it has
  (`capabilities`), and a release requires the ones its reader needs (`needs`, in the release
  manifest's envelope: decoded before the strict body, and frozen — a change to it raises its
  format). A reader that lacks one refuses before it acts, exit 3, naming the feature and the
  Stowage release that brings it; a consumer relays that refusal, never decides it. A change that
  a reader older than it would misread or half-apply adds its feature name to `needs` in the same
  change; a version appears only in a refusal's hint. A tool that is not release-specific is pinned
  by its own lock (`stowage.lock`, OpenTofu's `required_version` and `.terraform.lock.hcl`), never
  by a file of ours.
- **Inputs digests are complete**: anything that can change an artifact enters its node's digest,
  and nothing else does (the version only where the artifact embeds it). A change to what a node
  reads updates `internal/graph` and its tests together.
- **Determinism**: iterate maps through sorted keys wherever order reaches output or a digest.
- **The registry is the single deployment point**: nothing reaches an operator except through it.
- **A release is run by the installer it carries; a binary frozen at creation runs creation
  steps only.** Every operation on an install is performed by the release it acts on (Docker: the
  kept `<dir>/<short>-stow`, replaced by each upgrade; the VM: its own installer, over SSH;
  Kubernetes: the installer of the release the cluster runs, fetched by the digest it records),
  or by tooling that depends on no release. The seed's `ctl_path` (the creating release's
  installer, on the operator's machine) serves the create alone: no step that outlives it — power,
  a destroy-time step, a kit taken by a running box — reads it. A hypervisor operation (create,
  power, stop before a destroy) needs the hypervisor alone: no registry, no release, no SSH to the
  guest; the hypervisor's own provider does it where it can, the OpenTofu provider natively where
  it cannot, each such gap documented with the upstream limit that justifies it.
- **Stowage knows no project.** Projects depend on Stowage, never the reverse: no project name,
  path or behaviour appears in code, docs, examples or tests. Examples are fictional
  (`examples/minimal`, `examples/full`).
- **Cryptography: strongest by default, moved by the upgrade, one place per algorithm.** A new
  install uses P-384/SHA-384 or a post-quantum hybrid wherever Stowage (or its provider, module or
  VM) is at both ends; an older install is moved by its upgrade, with no fallback or compatibility
  field, and the CHANGELOG says what its operator does. Toward a third party's client an
  algorithm is only added, never removed. Each algorithm is one constant or one ordered list; a
  format another tool reads carries keys as typed entries picked by one preference order, never a
  field named after an algorithm (`public_key_p384`). Every algorithm in use is in DESIGN's
  cryptography inventory, with the upstream release that would bring its post-quantum successor.
- **No mTLS, no client certificates**: registry auth is a pull account + a publisher token.
- **Operator-facing terminal UI goes through `internal/ui`**: every output of `stowage` and
  `<short>-stow` meant for a person is written with its `Printer` (heading, OK, warn, error, dim,
  bold, `Field`, `Warning`), its `Table`, its `Spin`/`Wait` and its `RunLog` (checklist, progress,
  `LogLine`/`Key`), under its one styled/plain rule — so a terminal gets one look and everything
  else the plain text. A new listing is a `Table`, a new wait a spinner or wait, a new question
  goes through `internal/install`'s Prompter (huh, its accessible line mode); a missing style is
  added to `internal/ui`, never written beside it. Charm's packages (lipgloss, bubbles, bubbletea,
  huh, `charmbracelet/x`) are imported only by `internal/ui`, huh by the prompter
  (`internal/install/prompt.go`) too, and `charmbracelet/x/ansi` by a test that strips escapes;
  no other Go file writes a terminal escape. **Plain output is a contract** (not a terminal,
  `--json`, `--sarif`, accessible mode, `NO_COLOR`): suites and tools read it, so a change to it
  is deliberate, its golden updated in the same change, and a command or message path added or
  converted gets a plain golden. Every interactive step also works without a TTY (flags,
  environment, `--answers` file) and in accessible mode.
- **Dependencies**: licence compatible with Apache-2.0, maintained (e.g. `go.yaml.in/yaml/v3`, not
  the archived `gopkg.in/yaml.v3`), added through `make tidy`. Prefer the standard library.
- **OpenTofu modules are written against the provider's latest release**: before writing or
  changing a module, read that release's official docs and check every resource, data source,
  argument and exported attribute it uses against the provider's schema (`tofu providers schema
  -json`; `tofu validate` does not check an element of a list attribute), and pin that release with
  its lock file's checksums. A module that can run is applied for real before it is called proven.
- **Comments state what the code does now** and the invariant to preserve — never history, review
  rounds or plans.

## Test rules

- Every package with logic has tests; run them with the race detector (the gate does).
- **Every lint rule has a case** in `TestEachRuleFires` (minimal), `TestEachRuleFiresOnFull` or
  `TestEmptySections` that mutates a clean example and expects the rule's error; every provider
  validation has one in `providers_test.go`. The clean examples passing (`TestExamplesAreClean`)
  are the positive control every negative case depends on. `testutil.Edit` fails unless the text it replaces occurs
  exactly once, so a mutation cannot silently do nothing.
- A decision against a boundary (month guard, ranges, caps) is tested on **both sides** of it.
- A parser of untrusted text (versions, tags, compose variables) gets a property or fuzz test, not
  only examples.
- Tests never touch the network or the host's Docker; filesystem state lives in `t.TempDir()`.
- A test writing a program it runs writes it with `testutil.WriteExecutable`, never `os.WriteFile`: a
  child another parallel test forks holds every descriptor of the process until it execs, and a
  program held open for writing cannot run (ETXTBSY), so a shell runs the next one `PATH` names —
  a real one. `TestNoTestWritesAProgramWithWriteFile` refuses the other way.
- A suite (`test/*.sh`, under `pipefail`) pipes into `test/lib.sh`'s `drained` (or `lacks`, its
  opposite), never into `grep -q`, `grep -m` or `head`: a command that stops reading at its first
  match kills the one still writing with SIGPIPE, and the check fails whatever it found, more often
  under the parallel suites' load. A first line is `sed -n 1p`; neither helper is negated (a negated
  grep passes on its failure). `TestNoSuitePipeClosesEarly` refuses the other way.
- Terminal UI stays in `internal/ui`: `TestNoUIOutsideInternalUI` refuses a Charm import outside
  the places the code rule allows and a terminal escape (`\x1b[`, `\033[`, `\u001b[`, an ESC
  rune, however spelled) in a non-test Go file outside `internal/ui`; `TestNoPromptBypassesTheForms`
  refuses a question asked around the prompter. A styled print is tested against its plain golden
  with the escapes stripped (`ansi.Strip`).
- **Fast**: `go test ./...` stays around 4 s. A test never waits out real seconds — a timeout is
  scaled by an unexported unit or delay the test shortens — and a test that sets no environment
  and no package variable runs with `t.Parallel()`.
- `examples/minimal`, `examples/full` and `examples/stateless` stay lint-clean
  (`TestExamplesAreClean`): minimal is the phase-1 lifecycle smoke target, full uses every spec
  key and is the parity proof's working stack (`make e2e-full`, `make e2e-full-k8s`), stateless
  is a project without a database, a built image or a front (`make e2e-stateless`).
