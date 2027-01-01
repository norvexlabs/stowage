# The installer on Kubernetes (`<short>-stow k8s`)

[README](../README.md) · [Documentation index](../README.md#documentation)

A project with the `kubernetes` shape gets a `k8s` command in the same installer (bootstrap it as
above, then `sh <name>.sh k8s install …`). It drives the operator's own `helm` (≥ 3.14) and
`kubectl`, on the current kubeconfig context unless `--kube-context` says otherwise, and works in
the current directory. A release with no chart (published without the shape) is refused.

```bash
<short>-stow k8s install  [--namespace NS] [--release R] [--kube-context C] [--values FILE]…
                       [--image-registry PREFIX] [--image-pull-login | --registry-login-file FILE|-] [--registry-ca FILE] [--set KEY=VALUE]… [--set-file KEY=PATH]…
                       [--answers FILE] [--given FILE|- | --kit FILE|- [--kit-code-file FILE] | --secrets FILE|-]
                       [--no-input] [--accessible] [--timeout 10m] [--dry-run] [--no-provision]
                       [--unsafe-sysctls[=false]] [--json]
<short>-stow k8s updates  [--namespace NS] [--release R] [--kube-context C] [--channel C] [--version V]
          [--image-registry PREFIX] [--registry-ca FILE] [--json]      # the release upgrade --version would move to
<short>-stow k8s upgrade  [the same flags; --timeout 6m]                 # the NEW release's installer
<short>-stow k8s upgrade --version V [the same flags, but --given, --kit] [--unordered] # fetches V's installer
<short>-stow k8s rollback [--namespace NS] [--release R] [--kube-context C] [--revision N] [--timeout 6m] [--dry-run] [--json]
<short>-stow k8s status   [--namespace NS] [--release R] [--kube-context C] [--json [--values]]
<short>-stow k8s reset-db [--namespace NS] [--release R] [--kube-context C] [--yes] [--no-input]
                       [--accessible] [--registry-ca FILE] [--timeout 10m] [--dry-run] [--no-provision]
                       [--new-baseline [--set-file KEY=PATH]…]        # the NEW release's installer, across a baseline
<short>-stow k8s uninstall [--namespace NS] [--release R] [--kube-context C] [--data] [--yes]
                       [--no-input] [--accessible] [--timeout 10m] [--dry-run] [--json]
<short>-stow k8s provision [--namespace NS] [--release R] [--kube-context C] [--set KEY=VALUE]…
                       [--registry-ca FILE]                           # a project with a provision hook
<short>-stow k8s secrets rotate KEY [--stage | --finish] [--namespace NS] [--release R]
<short>-stow k8s secrets show KEY [--namespace NS] [--release R]   # a settable secret's value from the release's Secret, on a terminal only
                       [--kube-context C] [--timeout 6m]
<short>-stow k8s secrets export --recipient AGE_KEY… [-o FILE|-] [--namespace NS] [--release R] [--kube-context C]
<short>-stow k8s tune                                                 # what tunes the network (prints)
```

- Defaults: `--namespace <name>`, `--release <name>` (each a DNS label; a release name is at most
  53 characters).
- `--given FILE|-` takes what another install gives, in the format of `install --given` (`project`, `inputs`, `tls`; at most 1 MiB, strict, refused when encrypted, for another project or holding nothing). Its inputs are taken as an answers file's, so `--set`, an exported variable and `--answers` win. An input the project declares but not on Kubernetes (another `shapes`, a `when`) is left out and logged (`--given: KEY left out: not an input on Kubernetes`), one it does not declare is refused (`--given: <project> <version> declares no input KEY`), and a `tls` section is left out and logged (`--given: tls left out: on Kubernetes the chart's ingress owns the certificate`): a project that hands a certificate to a chart declares it as file inputs. On `k8s upgrade` the given inputs replace the recorded values, each logged (`changing KEY: <old> → <new>`, a secret `<redacted>`, a file by its digest), and once helm has settled the release the installer restarts each Deployment, StatefulSet and DaemonSet of the release reading a key given (`kubectl rollout restart`, then `rollout status --timeout`; a file input's readers include what mounts the files Secret), as helm rolls only what its templates change. The same value given again restarts them too. `--dry-run` prints the restart and does none. A restart that fails prints the release's endpoint and tips, leaves the provision hook unrun, and names the way on: `kubectl rollout restart <every workload reading them> --namespace NS --context C` once it can start, then `k8s provision`. `upgrade --version` refuses `--given` (`--given with --version: …`, naming the two steps and the bootstrap script of that version's installer): the installer it fetches may not take it, and standard input is read once. `upgrade --version` to the release that runs applies no input given, says so, and exits 0. Secrets outlive helm: a failed upgrade helm rolls back, or a `k8s rollback`, keeps the values given in the Secrets. `--set`, `--set-file` and `--answers` replace a recorded input on an upgrade the same way: logged, its readers restarted, changed or not. A flag wins over an exported variable, which wins over `--answers`, then `--given`; an exported variable alone never changes a recorded input. A key no input of the release has is refused (`no input of this release on Kubernetes is named KEY (inputs: …)`, exit 3), a secret the installer generates among them, whose own route the refusal names: `k8s secrets rotate KEY`, for one with `rotation: true`. A value whose form, text or file, is not the recorded one's is refused, as `--given`'s is. `reset-db --new-baseline` takes only an input the release adds.
- `--kit FILE|-` and `--kit-code-file FILE` take a handoff kit (its format, its code's sources and its refusals under the Docker shape's `--kit`), which then goes as `--given` does here, on an install and an upgrade: what it logs says `--kit:`, one left with nothing once its other-shape inputs and `tls` are left out is refused, as is `--given`'s (`--kit: nothing in the file is for this install: …`), and `upgrade --version` refuses it the same way (`--kit with --version: …`).
- `--unsafe-sysctls` gives the release's pods the network profile's settings of "Network
  tuning" (whatever the release's `tune.profile`, which Kubernetes does not read) whose
  namespace starts at a fixed default — `net.core.somaxconn` 8192, `net.ipv4.tcp_mtu_probing` 1,
  `net.ipv4.tcp_notsent_lowat` 131072, `net.ipv4.tcp_slow_start_after_idle` 0 — as the chart's
  `stowage.sysctls`; `--unsafe-sysctls=false` takes them away, and an `upgrade` without the flag
  keeps the release's list as it was given — the operator's own, set with `--values`, included;
  `--unsafe-sysctls` again gives the upgrading installer's (none after an install without it;
  `reset-db` installs again with the values it has). `upgrade --version V` to the release that
  runs applies nothing, and says so when the release does not have what was asked:
  `k8s upgrade --unsafe-sysctls` by that release's installer does. The installer of an earlier
  release, made before the flag, refuses it as unknown: `upgrade --version V --unsafe-sysctls`
  then fails, and its failure is followed by a note saying, if that is why, to run it without
  the flag (that release gives the pods none).
  The kubelet calls them unsafe: a node runs such a pod only when its configuration allows each
  (`allowedUnsafeSysctls`), else the pod fails (`SysctlForbidden`), helm waits out `--timeout`
  and rolls back, and the error names `k8s tune`. Pod Security admits them only at the
  `privileged` level: `install`, `upgrade` and `reset-db` given `--unsafe-sysctls` refuse at once
  (an upgrade keeping the release's, its pods running with them today, warns instead: the
  cluster's admission configuration may exempt the namespace),
  before anything changes, a namespace whose `pod-security.kubernetes.io/enforce` label names
  another level (`--unsafe-sysctls: namespace NS enforces the Pod Security level baseline, which
  refuses pods given those settings: label it privileged (…), or give the pods none (--unsafe-sysctls=false)`); a
  namespace without the label (the cluster's default level applies), not there yet, or one the
  operator may not read is not checked. A pod's namespace copies its node's TCP buffer
  sizes and sizes its SYN queue from the node's memory, which the installer does not read: those
  are the node's own tuning. `k8s tune` prints the settings, the kubelet's `allowedUnsafeSysctls`
  list (and its `--allowed-unsafe-sysctls` flag) and how a node is tuned: `<short>-stow tune` on
  the node (see "Network tuning" ([tuning](tuning.md)); the daemon's file is left out where no Docker answers). With a
  `host` block it also prints what the project asks of every node, which the node's operator
  gives it: each module (`module <name>: loaded at boot` or `blocked`, its options, its reason) and
  each package (`package <name> (Debian's name)`, its reason), each firmware file (`firmware
  /lib/firmware/<path> (or compressed)`, its reason), each service's whole cores (`service <name>:
  N whole cores of its own`, or for a share `whole cores of its own as a share of the host's (cpus:
  { percent: … }), which Stowage does not compute for a node: set the chart's CPU requests and limits
  by hand to …`, its percent of the node's cores beside CPU 0's, rounded down, within its min and
  max: a pod of the Guaranteed class
  on a kubelet of the static CPU manager policy), each interface (`interface <role>: a NIC playing it` or `a tun device its service opens`,
  with networkd's settings, and under it the node's firewall rules its `forward` and a service's
  `transparent` need: `iptables -I FORWARD …` and `ip6tables -I FORWARD …` for the role's traffic
  out and its replies, nft's `socket transparent 1` accept), each kernel argument (`kernel
  argument <name>[=<value>]`), each setting (`sysctl <key> = <value>`) and, under `host.power:
  performance`, what it holds the CPUs at.
- `install` refuses a namespace that already has the release, in any helm status (`unknown`,
  which `helm list` never shows, included: `helm status` tells it) (it names `upgrade`). It creates
  the namespace when missing (one the operator may not read is taken to exist), then applies, with `kubectl apply --server-side --field-manager
  stowage`, the Secret `<release>-stowage` (type `Opaque`): every `secrets` key, generated as the
  Docker shape generates it, and every input that applies to Kubernetes (`shapes` empty or
  holding `kubernetes`, and no `when`: a front mode is Docker's), resolved as the Docker shape
  resolves inputs (`--set`, the environment, `--answers`, the terminal form, the default). When
  the project has a `token` pull account with a password (the baked one, or its variable's,
  which wins) and the release is pulled from the project's registry, it also applies
  `<release>-stowage-pull` (type `kubernetes.io/dockerconfigjson`, the account for the registry's
  host); a first install with a `token` account and no password is refused (the cluster could not
  pull the images). Both carry the labels `app.kubernetes.io/managed-by: stowage`, `app.kubernetes.io/part-of:
  <name>` and `app.kubernetes.io/instance: <release>`; a Secret of either name without all three
  (another tool's, another project's, another release's) is never read or written over (the run is
  refused). A Secret an earlier
  install left is kept: its values are never asked or generated again (a first install still
  takes `--set` over them), and keys it holds that the release does not know are kept.
- Then it pulls the chart by the digest the release manifest records
  (`<prefix>/charts/<name>-<channel>@sha256:…`, at most 64 MiB, checked against that digest) with
  the pull account, or anonymously for public images, or the Docker client's own login (a
  mirror, `docker-config`, no password), into a private temporary directory, and runs `helm
  upgrade --install <release> <chart> --wait --timeout <T>` with `--atomic` (helm 3) or
  `--rollback-on-failure` (helm 4): a release that does not become ready is rolled back (removed
  on a first install; the Secrets are kept, and the next `install` reuses them). While the release
  awaits its data (the label `stowage.dev/restore-awaited` below, written by this run or an
  earlier one), helm runs without `--wait` and without `--atomic` / `--rollback-on-failure`: a
  release ready only on its data is neither failed nor removed, and the run logs `helm: not
  waiting for the release to be ready: it awaits its data …`; a helm failure then leaves the
  release as helm applied it (`helm left the release as it applied it …`, naming `k8s status`
  and the command to run again with this run's flags: `k8s upgrade` when helm left the release
  `deployed` or `failed`, `k8s install` when it recorded none, and none when the release is in
  another status or cannot be read). Nor does a restart of the workloads reading a value an
  upgrade or `secrets rotate` changes wait for them to be ready (`kubectl rollout restart`
  without `rollout status`; logged `kubectl: not waiting for the restarted workloads to be ready:
  …`). A Secret `<release>-stowage-provision` that cannot be read (of a project with a provision
  hook) refuses these verbs before they change anything, naming it. Once `k8s provision` removes the
  label, deploys are judged again. helm gets a
  values file of the installer's, `stowage: {registry, secret, pullSecret, files, release:
  {installer, installerRelease}, services}`, then each `--values FILE` in order (they win).
  `services` is written for a release whose inputs choose images (`services.<name>.image` in
  [spec](spec.md)), on every install and upgrade: by such service, `{image: <key of images:>,
  gpu: true|false}`, the choice its input's value takes (`stowage.services.classifier.image` is
  `classifier-gpu`, say). The chart resolves the image through `stowage.images[<key>]`, which
  keeps every key, and sets the GPU request itself (`nvidia.com/gpu`) from `gpu`.
  `release.installerRelease` is the release it was recorded for (`<version>/<revision>`), and
  `release.installer`, merged into
  the chart's `stowage.release`, is the release's installer image by the digest its release
  manifest records, read as the provision hook's below, on every install and upgrade (empty when
  it cannot be read, which is logged: `the release's installer image is not recorded (status
  --json leaves it out): …`, so a reused value never names another release's); `helm rollback`
  takes it back with the revision's values.
- Once helm has settled the release (`install`, `upgrade` — the same release applied again
  included — and `reset-db`), the installer runs the provision hook, unless `--no-provision`
  (`k8s provision` runs it later). A failed hook leaves the release as it runs (an upgrade is not
  rolled back) and names `<short>-stow k8s provision …` and its `--set KEY=VALUE`, with the keys the
  hook returned. Before anything changes, the run reads the release manifest of its own release
  under its tag in the registry the release is pulled from (`<prefix>/<name>-release`; it must be
  this installer's version and revision, signed by a key the installer carries when it carries
  any) for the digest of the release's installer image (`<prefix>/<name>-installer@sha256:…`):
  none there refuses the run, as does an account that may not, in the namespace (each asked with
  `kubectl auth can-i`: the first alone, so a credential plugin signs in once, then the rest at once;
  a question it cannot answer yes or no is an error, not a refusal), create,
  get, list, watch and delete `jobs.batch`, get, list and watch `pods`, get the `log` subresource of `pods`, create and
  patch `serviceaccounts`, `roles` and `rolebindings` (`rbac.authorization.k8s.io`), get, create
  and patch `secrets` and get `configmaps` — `--no-provision` deploys without them. The hook then runs as the Job `<release>-stowage` (created with
  `kubectl create`, waited for, its pod's logs copied to the installer's output, then deleted,
  whatever happened; one an earlier run left is deleted once it has ended, one that still runs
  refuses the run, one of that name the installer did not create is refused): one pod, never
  retried (`backoffLimit: 0`), `restartPolicy: Never`, an `activeDeadlineSeconds` of the hook's
  30 minutes and 5 more, `ttlSecondsAfterFinished: 3600`, the release's pull Secret (its
  `stowage.pullSecret` value), `seccompProfile: RuntimeDefault`, no service links and no
  ServiceAccount token mounted, and the installer image pinned to its linux/amd64 image
  (`<prefix>/<name>-installer@<that image's digest>`: the installer image is an index of one image
  per platform, and the Job runs the one the release's images run; its pod's `nodeSelector` is
  `kubernetes.io/os: linux` and `kubernetes.io/arch: amd64`, as neither runs on another node: on a
  cluster without a linux/amd64 node it stays pending, and the hook is given up after 10 minutes
  with `the Job <release>-stowage: its pod cannot be scheduled: <the scheduler's message> (it runs
  on a node labelled kubernetes.io/arch=amd64 and kubernetes.io/os=linux alone, …)`, the part in
  parentheses added only when the scheduler's message holds `node(s) didn't match Pod's node
  affinity/selector` or `node(s) didn't match node selector` (any other reason, such as memory, a
  taint, pod affinity or anti-affinity or a topology spread constraint, is its message alone); the installer
  reads the index with the release's pull account and registry CA before anything changes, and
  refuses the run, naming the installer image, when it cannot read it or the index has no
  linux/amd64 image; an installer image a `stowage` before 0.40.0 published, one linux/amd64 image,
  runs as it is); the Job and its pod carry the three Stowage labels and
  `app.kubernetes.io/component: stowage-provision` (a chart with default-deny NetworkPolicies
  admits it by them: ingress to the Services the hook calls, and egress for `record` to the
  Kubernetes API server). Its steps: `copy` (the installer image, an init container) puts the
  installer on the pod's `emptyDir`; `check` (the same, an init container) patches the outputs
  Secret with nothing, proving the way to it (its grant, the network) before the hook makes
  anything; then side by side `provision` runs the hook's `cmd` in the
  hook's image (as its own user, which must not be root — `runAsNonRoot`, as the restricted Pod
  Security standard requires —, no privilege gain, every capability dropped, a read-only root
  filesystem with `/tmp` an `emptyDir`, its only writable path besides the installer's), wrapped by that
  installer, which sends its stdout to the `emptyDir` — never to the pod's log, which a cluster's
  log collectors ship — and its stderr to the log; and `record` (the installer image) follows that
  stdout and writes each `KEY=VALUE` line into the Secret `<release>-stowage-provision` as it
  arrives, as Docker records them (the same grammar, bounds and refusals), so a value printed
  survives a pod stopped later (an eviction, the deadline, an interrupted installer, which
  deletes the Job: a last read first); it ends once the hook has, trying the last values for up
  to 2 minutes while the API server cannot answer (a refusal, a 4xx, is final). As on Docker, the hook is stopped past
  1 MiB of stdout or a line past 64 KiB (a CRLF line's `\r` not counted). A read of the Job or its pod that fails is
  tried again (for up to 2 minutes), never taken as the hook's end.
  The three installer steps (`copy`, `check`, `record`) run as uid 65532 (non-root, read-only root filesystem, no privilege
  gain, no capability); only `check` and `record` hold the token of the ServiceAccount
  `<release>-stowage-provision`, whose Role allows `patch` on that one Secret by name and nothing
  else. The hook's container receives the keys its `env` lists that the release's Secret
  `<release>-stowage` holds and every key of `<release>-stowage-provision` (what it returned
  before), each by `secretKeyRef` (never `envFrom` of either Secret; a file input as its file, see "File inputs" ([installer](installer.md)) under the installer), a safe default it lists as
  its value (the Secret holds none) unless the chart's ConfigMap names that key (the chart's
  value then stands), plus `STOWAGE_NAME`,
  `STOWAGE_PROJECT_VERSION` and `STOWAGE_REVISION`, and, as `envFrom`, the ConfigMap
  `<release>-stowage-provision` when the chart renders one (optional: how a chart gives the hook
  what only it knows, such as its Services' in-cluster URLs; no secret belongs there). A pod that
  cannot start (an image it cannot pull, a configuration refused), whose hook step ended without
  recording how the hook ended (killed for its memory, say), or whose record step ended while the
  hook ran is given up after 2 minutes, as is a Job whose pod is not created (naming `kubectl
  describe job`); one no node takes, after 10 (a cluster autoscaler may be adding one). A failed
  pod's error is the `check` or `record` step's own (keys, never values), and the logs of the
  steps that ran are copied. The outputs Secret, the
  ServiceAccount, the Role and the RoleBinding carry the three Stowage labels, are applied
  server-side (the Secret's data only ever patched) and stay, as the other Secrets do. A key of
  `<release>-stowage`, a safe default or a key of the chart's ConfigMap is not one the hook may return (`record` refuses
  it, as Docker refuses a recorded key), and one the outputs hold already (or one that is no
  variable name) is dropped before the run. The keys recorded are
  printed (`provisioned: K… (in the Secret <release>-stowage-provision)`), never their values. A
  chart needs no helm hook Job of its own for this.
- `k8s provision` runs the hook again on the release (refused: a `pending-…` release, one with no
  Secret `<release>-stowage`, one running another release than this installer's, a project
  without a hook). `--set KEY=VALUE` sets a value the hook returned before (a key of
  `<release>-stowage-provision`) or declares it returns (`hooks.provision.returns`), `--set KEY=`
  forgets it: a merge patch of `<release>-stowage-provision` from a private file (never a command
  line), before the Job runs, which hands it to the hook. Any other key is refused, as is one the
  release's Secret, a safe default or the chart's ConfigMap `<release>-stowage-provision` holds:
  a recorded input is `k8s upgrade --set`'s to change. A failed hook's message names
  `k8s provision --set` and the keys it returned or declares.
- `upgrade`, run by the new release's installer, requires the release in the namespace, refuses
  one helm is still working on (`pending-…`), one in a status but `deployed`, `failed`,
  `superseded` or `uninstalled` (helm's `unknown`, an interrupted `uninstalling`: `release R in NS
  is in helm's <status> status: \`helm history R --namespace NS\` shows it; repair or uninstall it
  with helm first`; `rollback`, `upgrade --version` and `provision` refuse it too), one
  uninstalled with its history kept (every verb acting on the installed release but `rollback`,
  which brings it back, refuses it as absent, `install` too, exit 3: `release R in NS is
  uninstalled, its history kept: nothing runs; \`… k8s rollback …\` brings it back; to install <v>
  afresh, \`helm uninstall R --namespace NS\` drops its history, then \`… k8s install …\``), one not installed from a chart Stowage published or
  of another project, and one running a later release by the scheme the release records (it
  names `rollback`; a `command` scheme is not ordered), and one running another schema baseline
  (see "Schema baselines" ([installer](installer.md)); it names `reset-db --new-baseline`). The same release is applied again: that is
  how values change (`--values`). It adds to the Secret the secrets and inputs the release adds
  (asked as on an install), takes `--set`, `--set-file`, `--answers` and `--given` over the recorded
  inputs (above) — an advanced input given empty is recorded no more, back to the chart's own default
  (`removing KEY`, and `KEY removed` under `--dry-run`), a required one given empty is refused (`KEY is
  required`), and an input never given, holding its default that names another (`${KEY}`), follows
  that one, all as on a Docker re-run: its default, as the new release words it, expanded again,
  logged (`changing KEY: old → new`), what reads it restarted. The upgrade alone keeps its value. The
  release's Secret lists those inputs in its annotation `stowage.dev/derived`; on a Secret written
  before it had one, a value equal to the expansion of the running release's default or of the new
  one's reads as such; `k8s secrets rotate` leaves the list as it is —, then runs helm
  as `install` does, with `--reset-then-reuse-values`: the new chart's values, then every value
  given at earlier runs (the installer's and the operator's `--values`), then this run's. By
  default the chart and the images come from the registry the release was installed from. An
  upgrade with no pull password refreshes no pull Secret and gives `stowage.pullSecret` the one
  the release names, once `kubectl get` sees it (none named: `""`, given explicitly, never reused
  unseen); one gone is refused on the release's own registry with a `token` pull account (`the
  pull Secret S the release names is gone: set TOKEN_ENV (the pull account U) to write it
  again`), and elsewhere (a mirror) logged and given as none — unless `<release>-stowage-pull`
  holds the login `--registry-login-file` gave for the images' host, which the pods then name
  (`the pull Secret S the release names is gone: the pods name <release>-stowage-pull`).
- `upgrade` drops, from the Secret `<release>-stowage`, the value of an input the release no
  longer declares (fetching the installer of the release the helm release runs, as for the schema
  baseline: one that cannot be read keeps every value), saying `input KEY is not in <name>
  <version>: dropped`; the server-side apply removes it. The provision hook's run drops, from the
  outputs Secret, a key the previous release's hook declared in `returns` and this one's does not.
- `upgrade --version V` resolves V as the Docker shape does, among the release manifests of the
  registry the release records (or `--image-registry`), on its channel, refuses it unless it is
  signed by a key this `<short>-stow` carries (when it carries any), orders the release
  against it (already on it: a note; later: refused, naming `rollback`; a `pending-…` release is
  refused first, as `upgrade` refuses it; under a `command` scheme, another version than the
  release's as written is refused unless `--unordered`, as on Docker ([installer](installer.md)),
  its fix ending `or a plain k8s upgrade (the channel's release)`), then fetches V's
  installer into `./.stowage-next-<random>/` and runs its `k8s upgrade` with the other flags given.
- From the bootstrap script, whose release the operator did not choose, `k8s upgrade` without
  `--version`, given a change to the release that runs (`--values`, `--given`, `--kit`,
  `--unsafe-sysctls`, `--registry-login-file`, `--image-pull-login`, `--image-registry`, or a
  recorded input by `--set`, `--set-file` or `--answers`), refuses (exit 3) when the
  cluster runs another release than the script's, rather than move it there with the change:
  `release R in NS runs <name> <version> (revision N), and this installer carries <version>
  (revision M): an upgrade with <flags> would move it to <version> as well. To change the release
  that runs, run the installer of <version> (revision N), ``docker run --rm
  <prefix>/<name>-installer@sha256:… > <name>.sh``, with the same arguments; to move it to
  <version> with the change, add --version <version>` (the command left out when the release
  records no installer; with `--given` or `--kit`, which `--version` does not pass on, the move
  ends ``run `<short>-stow k8s upgrade … --version <version>` with this command's
  --image-registry, --registry-ca first, then this command again with the installer of the release
  it then runs (`<short>-stow k8s status … --json` names it by digest)``, naming those of
  `--image-registry`, `--registry-ca`, `--registry-login-file` and `--image-pull-login` the run
  was given). A flag given its default value (`--image-pull-login=false`, `--image-registry=`),
  `--image-registry` naming the registry the release records, and `--unsafe-sysctls` giving the
  settings the release has are no change, nor is an input the script's release adds, which its Secret
  may hold already once such an upgrade failed (the running release's own list of inputs, read from its
  installer, decides; when it cannot be read, what the Secret holds): such an upgrade
  chooses the script's release, checked against its channel as any.
  This holds for the channel's latest script too. An installer run otherwise (fetched by
  `--version`, or saved), or a script run with `STOWAGE_PINNED` set (a tool that chose the
  release, as the OpenTofu provider), moves it with the change. The other verbs acting on the release that runs (`provision`, `reset-db`,
  `secrets`, `kit`) refuse another installer than its own, naming it so.
- `updates` says which release `upgrade --version` would move the release to, as the Docker
  shape's `updates` does ([installer](installer.md)): the latest revision of the version the
  channel's pointer names (the channel the release's values record, or `--channel C`), or with
  `--version V` V's latest revision on it,
  read from the registry the release records (or `--image-registry`; `--registry-ca` its CA, the
  Docker client's login for its host where it asks for one) and refused unless it is signed by a
  key `upgrade --version` trusts (the installer's, narrowed to those the values list). It prints
  `<release> on <channel>: release R in NS runs <release>` with the changelog, or `no upgrade on
  <channel>: release R in NS runs <release>, the release found is <release>`, another channel's
  release shown, never offered (`release R in NS follows <channel>: \`k8s upgrade --version\`
  moves it on <channel> alone`), and a later release published without an installer said so
  as on Docker; `--json` the same object
  as Docker's. No helm release there is refused with the missing release's refusal of every verb
  (exit 3, no object printed), and a `pending-…` release as `upgrade` refuses it. It changes
  nothing.
- `rollback` refuses a `pending-…` release, as `upgrade` does, then runs `helm rollback <release>
  <N> --wait --timeout <T>` (without `--wait` while the release awaits its data, as a deploy
  above) and prints what the release runs then. Without `--revision N` (a
  negative one is refused) it reads `helm history`: a release uninstalled with its history kept
  goes back to its last revision; after a revision that did not deploy (an upgrade or a rollback
  that failed and was left), it goes to the latest revision that deployed; otherwise it goes back one upgrade, to the latest revision
  that deployed before the one the release runs came from (a revision a rollback made comes from
  the revision it copies) and ran other values or another chart than what runs, so it never picks
  a failed revision or a copy of what runs (an upgrade that changed nothing). When there is none
  (a first install, or a release back to it) it is refused, and `helm history` lists the
  revisions to pick one. The Secrets are not changed. `--dry-run` passes helm's own.
- The schema check (`shapes.kubernetes.schema: { url_env, image }`, with the `sql` schema-compat
  provider): `upgrade` (to another release) reads the database's schema before helm migrates and
  records it in the revision's values (`stowage.schemaFrom`; empty when it could not be read, so an
  earlier value is never reused), and `rollback`, before helm is called, refuses as Docker's and
  the VM's rollbacks do: a rollback barrier (`barrier_after`) since the schema the upgrade from the
  target revision recorded, or a newer schema than that, which the target release's
  `reads_newer_image` does not read (its label, read from the image in the registry, its release
  manifest signed by a key this installer carries). Each query runs as a pod
  `<release>-stowage-schema-<8 hex>` in the namespace, made from the pod template of the workload
  running `reads_newer_image` (its `env`, `envFrom`, pull Secrets, service account, node selector
  and tolerations), with `image` (the release's, by digest) in its place running `psql … -c
  <query> "$(<url_env>)"`, non-root, read-only, deleted once read (it needs `pods` create, get and
  delete and `pods/log` get). A check that cannot run (nothing recorded, a revision helm made by a
  rollback, the pod refused) is logged and does not refuse; without `shapes.kubernetes.schema`
  nothing is checked, and lint warns.
- `status` prints what the release runs (name, version, revision, channel) and its registry,
  `endpoint  http://<release>-<service>.<namespace>.svc:<port>` when the spec names an `endpoint`
  (see "Extensions" ([extensions](extensions.md))), then `helm status`; after an uninstall that kept
  its history it prints instead `release R in NS is uninstalled, its history kept (revision N):
  \`<short>-stow k8s rollback …\` brings back <name> <version> (revision M)`. `status --json` prints one JSON object for a program
  instead, with the Docker shape's `status --json` names (`format`, `name`, `installed` with `installer`,
  `channel`, `installing`, `previous`, `inputs`) and `helm` in place of `services`, never a
  value of the release's Secret:
  ```json
  {
    "format": 2,
    "name": "notes",
    "installed": { "version": "2.0.0", "revision": 1, "installer": "<prefix>/notes-installer@sha256:…" },
    "channel": "stable",
    "previous": { "version": "1.0.0", "revision": 1, "installer": "<prefix>/notes-installer@sha256:…" },
    "inputs": ["ADMIN_EMAIL"],
    "registry": "<prefix>",
    "helm": { "revision": 2, "status": "deployed" }
  }
  ```
  `installed` is what the release's values record (`stowage.release`, its `installer` absent
  when empty or when `installerRelease` names another release than the one they record — a value
  helm reused from another release's — as for `previous`); `installing` is `true` while helm's status is `pending-install`, and
  `install_failed` is never set (helm's status tells a failed operation); `previous` is the
  release the revision `k8s rollback` (no `--revision`) goes back to records in its values,
  `null` when there is no such revision (before an upgrade) or its values record no release of the
  project — never the revision `installed` is read from, though it may be the same version and
  revision of the project run with other values (an upgrade that changed only values). After `helm uninstall --keep-history`
  nothing runs: `installed` is `null` (and `channel`, `installing` and `inputs` are left out),
  `previous` is the latest revision's release, which `k8s rollback` brings back, and `helm` says
  `uninstalled`. A helm read that fails fails the command; `inputs` the keys of the release's inputs the Secret
  `<release>-stowage` holds, sorted (`[]` when none), told only when something is installed and this
  installer carries that release (its version and revision) — absent (unknown) otherwise; only
  then is the Secret read, and one of its name another tool wrote refused, as every verb refuses
  it; `registry` the image prefix the release's values record (`stowage.registry`: the last
  deploy's `--image-registry`, else the release's); `helm` the release's latest revision (`helm history`) and its status (`helm list`).
  With no release of that name in the namespace, `status` (with or without `--json`) is refused
  (exit 3, as Docker's `status` of a directory that holds no install); without `--json` it prints
  nothing on standard output, with it the refusal's object, `absent` `true` (as Docker's: `{"format":
  1, "refused": {"reason": "…", "fix": "…", "absent": true}}`), which every other refusal of
  `status --json` prints too, without `absent` (a release not installed from Stowage's chart);
  standard error says ``error: no release <release> in <namespace>: `<short>-stow
  k8s install --namespace NS --release R` installs <version>`` (`--kube-context C` added when
  given), and the refusal's fix is ``install first: `<that install>` ``. `provision`, `reset-db`,
  `secrets rotate` and `kit create` / `kit check` refuse it the same way.
- `secrets rotate KEY` is the Docker shape's three passes on the release's Secret
  `<release>-stowage`, run by the installer of the release it runs (another is refused, as are a
  release with no such Secret and a `pending-…` one): each pass
  applies the Secret, then restarts the Deployments, StatefulSets and DaemonSets the release's
  manifest makes in its namespace that read the key (a `secretKeyRef` of the Secret naming `KEY`,
  `KEY_NEXT`, `KEY_PREVIOUS` or `KEY_ACCEPTED`, or the whole Secret by `envFrom`, a secret volume or a projected
  one), one after the other (`kubectl rollout restart`, then `kubectl
  rollout status`, each bounded by `--timeout`). The chart gives `KEY_NEXT` and `KEY_PREVIOUS`
  (or `KEY_ACCEPTED`, the one of them that holds a value, as on Docker; the Secret holds the three)
  to the pods that check the value. A secret's `finish_check` (see "The finish check" in
  [installer](installer.md)) runs before `--finish` changes the Secret, as the Job
  `<release>-stowage` (the provision Job's name: refused while a hook runs), of the check's container
  alone, its exit status read from its pod and its log printed; the Job is deleted after it. It reads
  no registry, and needs no more of the account than to create, read and delete Jobs, read pods and
  their logs, and read ConfigMaps (another is refused first, naming what it lacks); it gets the keys of the chart's ConfigMap
  `<release>-stowage-provision` too, as the hook. A `KEY_PREVIOUS` that changed while the check ran is
  refused, nothing dropped.
- `secrets export --recipient age1…` (repeatable, 1 to 16 keys, classic `age1…` or post-quantum
  `age1pq1…`, never both in one list, classic keys alone warned about, as on Docker; `-o FILE`, default
  `<name>-secrets.age`, 0600, never over a file; `-` for standard output) writes the release's
  secrets for a disaster recovery in the format of the Docker shape's `secrets export` (see
  `secrets export` in [installer](installer.md)), encrypted to those age public keys and
  ASCII-armored: the generated secrets (a rotated one's `KEY_NEXT`, `KEY_PREVIOUS` and
  `KEY_ACCEPTED` with them) and the secret inputs on Kubernetes that the Secrets
  `<release>-stowage` and `<release>-stowage-secret-files` hold, and what the provision hook
  returned (`<release>-stowage-provision`), and the inputs on Kubernetes it records that are no
  secret, a file input as `stowage-file:<base64>` (`given: {project, inputs}`, as `--given` reads
  it). The pull Secret (the operator's credential) is never
  in it, nor a front CA or other TLS material (the chart's ingress owns the certificate). The keys are checked before
  the cluster is read; it is run by the installer of the release it runs (another is refused,
  naming it, as are no release, an uninstalled one, one without the Secret and another tool's
  Secret of these names) and needs `get` on Secrets in the namespace. No value is printed. The
  file restores on any shape: `install --secrets` on Docker or the VM, `k8s install --secrets`
  here; a key that is no secret of the release there is left out, said.
- `install --secrets FILE` (`-` for standard input; the file `secrets export` wrote on any shape,
  decrypted) makes a first install with those secrets, by the Docker shape's rules: every
  generated secret the file holds is taken (one it lacks is generated, said; a rotation under
  way goes on), its secret inputs on Kubernetes are given (under `--set` and `--answers`, over
  the environment), a key that is no secret of the release on Kubernetes (a Docker-only input,
  the Cloudflare token) is left out and said, and a `front_ca` is left out and said; the inputs
  of its `given` section are given as `--given`'s are (`--set` and `--answers` win), one this
  release does not declare on Kubernetes (undeclared, a route's domain, or an input of other
  shapes alone) is left out and
  said (`--secrets: KEY is no input of <project> <version> on Kubernetes: left out`), never
  refused, and its `tls` and the file's `front` section are left out and said (a section left with
  nothing is skipped, never refused). An export over the 1 MiB `--secrets` takes is refused as on
  Docker, its fix naming `<short>-stow k8s upgrade --given FILE` for an input and `<short>-stow k8s
  provision --set KEY=VALUE` for a provision value, with the release's flags. The export leaves out an input holding its
  default that names other inputs (as `k8s upgrade` tells it, above) when the release installed
  still words it so that it gives the value recorded: the release made again derives it again. Refused
  before the cluster changes: a file still encrypted, one of another project, an unknown field,
  over 1 MiB, a provision value that is no variable name or that a variable cannot hold, provision
  values, a `front_ca`, a `given` or a `front` section in a file without `export: true` (a new install's secrets, not an export), a `given` section `--given` would refuse, beside
  `--given` or `--kit`, or naming standard input with `--registry-login-file -`; and the Secret
  `<release>-stowage` already there (an install that stopped, or one uninstalled, kept it: a
  first install reuses it, so leave out `--secrets`, or `kubectl delete secret <release>-stowage`
  first). `k8s upgrade` takes no `--secrets`. What the provision hook returned is written,
  before helm, into `<release>-stowage-provision` (created when missing; a key it held is
  removed), labelled `stowage.dev/restore-awaited: "true"` in the same merge patch: the values
  belong to the old install's data, so no deploy (this install, an `upgrade`) runs the hook while
  the label is there — it logs `not provisioned: …` and names the way on: load the old install's
  backup into the release's database, then `k8s provision` runs the hook, and removes the label
  once it succeeds. While the label is there, helm judges no readiness (no `--wait`, no
  rollback on failure; see the deploy above), which that data may hold. A file without provision values awaits nothing: the hook runs as on any first
  install; unless a secret of the release has a `finish_check`, which has to read that data: the label is
  then written all the same, and on a release without a hook `k8s provision` only ends the wait (it
  refuses `--set`, and runs nothing). `--dry-run` says what a run would write there, and writes nothing.
- `reset-db` takes the release back to its first setup, run by the installer of the release it
  runs (another is refused, as is a `pending-…` release and a project whose `data.reset` names
  nothing). With `--new-baseline`, run by the installer of a release at another schema baseline,
  it wipes the release the same way and installs the installer's own release instead — the one
  way a release crosses a baseline. Before the wipe it writes the release's Secrets as `upgrade`
  does: the secrets and inputs the new release adds (asked, or refused without `--yes` values
  under `--no-input`) and the pull account it carries; the confirmation names what it adds. It is
  refused when the running release is this installer's, at the same baseline (`upgrade` moves
  it), or at one that cannot be told (never wiped on a guess: a release the registry no longer
  holds, one not signed by a key this installer carries, a mirror without it); without it, a
  release at another baseline is refused naming the flag. It reads the values the release was given (`helm get values`: the installer's and the
  operator's `--values`) and its manifest, pulls the chart as `upgrade` does from the registry the
  release records (`--registry-ca` trusts a mirror's CA for that read), then runs `helm uninstall <release> --wait`, deletes with
  `kubectl delete --wait` the PersistentVolumeClaims the manifest makes in the release's namespace
  and the ones its StatefulSets there claim (`<template>-<statefulset>-<ordinal>`, carrying the
  set's `selector.matchLabels`, as Kubernetes labels them; a set without them is skipped) — every
  one but those the chart marks `helm.sh/resource-policy: keep`, which it keeps (`keep_on_reset`
  is Docker's and the VM's) — and installs the same chart again with those values, as `install` runs
  helm (without `--wait` and `--atomic` while the release still awaits its data, as a deploy
  above: a kit's reset deletes its own hook Secret, and the provision Secret's label stays). The Secrets `<release>-stowage` and `<release>-stowage-pull` are kept, so the secrets and
  inputs are the ones first installed; the Secret `<release>-stowage-provision` (what the
  provision hook returned) is deleted after the claims, before the install, and the hook runs
  once the release is settled, as on a first install (`--no-provision` skips it), the dry run and
  the confirmation naming it; the chart's own hooks seed the empty data. Nothing is
  dumped first, a database outside the release (`external`) is not touched, and the release is
  down meanwhile. It asks on a terminal (default no); without one, or with `--no-input`, it
  refuses unless `--yes`. `--dry-run` prints what it would uninstall and delete. A failure from
  the uninstall on (helm may forget the release even when its wait fails) writes the values to a
  new file, `./<release>-values-<random>.yaml` (0600; an existing file is never written over; when
  the current directory refuses it, the run's temporary directory is kept and named), names the
  claims still to delete when they may hold the data (the `kubectl delete` with the namespace and
  `--context` the run used, read from `kubectl config current-context` when `--kube-context` was
  not given, shell-quoted), and the `k8s install --values` that installs the release again (with
  the run's namespace, release, that context and `--timeout`, `--image-registry` when the release came
  from another registry than the project's, and the `--registry-ca` given). `--timeout` bounds each helm and kubectl step.
- `--image-registry PREFIX` pulls the chart and the images from a mirror holding the same
  repositories (`charts/<name>-<channel>`, `<name>-<key>`, and `<name>-release` and
  `<name>-installer` for `upgrade --version` and the provision hook's Job). No pull Secret is
  written for it unless asked, so give the chart your own pull Secret through `--values`, or
  `--image-pull-login`: on `k8s install` or `k8s upgrade` (passed on by `--version`), it writes
  the pull Secret `<release>-stowage-pull` for the mirror's host (`stowage.pullSecret`) from the
  Docker client's login the installer reads the mirror with (its config, `DOCKER_CONFIG`, its
  credential helpers): its user and password (or `auth`). It is noted (`note: the pull Secret …
  holds the Docker login for <host> (user U), which anyone reading Secrets in the namespace
  reads: …`) — give it a long-lived, read-only pull account, as a password a credential helper
  renews (ECR, gcloud) expires in the Secret. Refused (exit 3) before any input is asked and
  before the cluster changes: no login for the host (`--image-pull-login: no Docker login for
  <host>`), one with no user and password a node pulls with (a token, a user or a password
  alone), and the flag on the host of the release's own registry when its pull account is
  `token` (a mirror's path on that host included, the host's letter case aside: the operator's own
  login there is never copied; with the token's variable set, the run writes the pull account's
  Secret); an `auth` that is not base64 fails. On the release's own registry
  read with the Docker login (`docker-config`, `none`) it writes the Secret as for a mirror. An
  upgrade from the mirror the release records takes it too, `--image-registry` left out;
  `--dry-run` reads the login and notes the Secret a run writes (`note: a run writes the pull
  Secret …`), writing nothing. `k8s upgrade --version` of the release that runs applies nothing,
  and says `--image-pull-login is not applied: an upgrade to the release that runs changes
  nothing`; one fetching an installer made before the flag fails on it as unknown, and the run
  notes that installer writes no pull Secret from a login (run that version without the flag, and
  give the chart your own pull Secret through `--values`). `reset-db` keeps the pull Secret and the
  values naming it (across a baseline, as `--registry-login-file` below says). A program with a pull account for the mirror gives it as a Docker config:
  `DOCKER_CONFIG` pointing at a directory whose `config.json` holds it.
- `--registry-login-file FILE|-` (`k8s install`, `k8s upgrade`, and `k8s upgrade --version`; `-`
  for standard input, which `--given -` or `--kit -` may not name too; an empty value is refused)
  gives the release its own login, minted for this install in the registry (revoking it leaves
  every other install pulling): a Docker config holding one `auths` entry (as Docker's
  `--registry-login-file` takes it, see [installer](installer.md)) for the host the release's
  images come from — the release's own registry, or the mirror (`--image-registry`, else the one
  the release records). The pull Secret `<release>-stowage-pull` is written from it, labelled
  `stowage.dev/pull-login: install`, and the installer's own reads of that host (the release, the
  chart, the installer image) take it. `k8s upgrade --version` reads the release and fetches its
  installer with it, then gives that installer the login on a pipe it inherits
  (`--registry-login-file=/dev/fd/3`, a descriptor it keeps from the processes it starts once
  read), never a file on disk, its standard input left its own; an
  installer made before the flag fails on it as
  unknown, and the run notes it (`note: if it refused --registry-login-file as an unknown flag …`:
  run that version without the flag). To the release that runs it applies nothing, and says
  `--registry-login-file is not applied: …`. That Secret is the login's record: a later run
  without the flag (`k8s upgrade`, `upgrade --version`, `updates`, `provision`, `reset-db`,
  `rollback`'s schema check, `kit create` and `kit check`) reads that host with the login it
  holds — after the pull account's password its variable (`token_env`) gives, and for that host alone; a Secret without the label is never read as a
  login — and `k8s upgrade` (or `reset-db --new-baseline`) keeps it (`the pull Secret … keeps the
  login --registry-login-file gave for HOST`) rather than write the pull account over it; the pods
  name it on an install, and on an upgrade (or `reset-db --new-baseline`) of a release naming it
  or none — one a run before stopped naming it for another host's images names it again once they
  come from its host: one whose values name another pull Secret keeps naming that one while it
  exists. A pull Secret kubectl cannot read (a denied read, an API error, a timeout) stops
  a run that writes it — `k8s install`, `k8s upgrade`, a `reset-db` that crosses to another
  release — before anything is asked or applied (exit 1, `the pull Secret <release>-stowage-pull
  could not be read (<kubectl's error>): run again once it can be read (the run needs `get` on
  that Secret in <namespace>) — a run that cannot see it would overwrite the login
  --registry-login-file gave`), its `--dry-run` alike; a run that only reads (`updates`,
  `provision`, `rollback`'s schema check, `kit create` and `kit check`, `upgrade --version` before
  it runs the release's installer, a `reset-db` of the release it runs) logs it (`the pull Secret … could not be read (…); this run reads the registry without the
  login it may hold`) and goes on without it. A labelled pull Secret whose login does not read is
  logged once by every verb (`the pull Secret <release>-stowage-pull: the login
  --registry-login-file gave does not read (…); this run reads the registry without it
  (`<short>-stow k8s upgrade … --registry-login-file FILE` gives one again)`), which goes on as
  one holding no login: a run writing the pull Secret with a pull account (the password its
  variable gives, else the one baked in) writes it over it, and an upgrade without one keeps
  naming the Secret the running release names. A run reads the pull Secret once per registry it reads, whichever verbs of it read that registry. A run with the
  flag replaces it; the pull account's password given in its variable replaces it, said, as does
  `--image-pull-login`, each write dropping the label. A run whose images come from
  another host than the login's never names it for them: the pull account, when the run has one
  for that host, replaces it (`… holds a login --registry-login-file gave for HOST, but the images
  come from …: the pull account replaces it`); otherwise the pods name no pull Secret (`… the pods
  no longer name it and pull from HOST without a login (`<short>-stow k8s upgrade
  --registry-login-file FILE`, FILE an auths entry for HOST, gives them one)`), on `k8s upgrade`
  and on `reset-db --new-baseline` alike. Refused (exit 3) before anything is asked or
  applied: a login for another host, a file that is not one `auths` entry, the flag with
  `--image-pull-login` (`give one`), and the flag with the pull account's password set on the
  release's own registry (both would write the pull Secret: give one). `--dry-run` prints `secret
  <release>-stowage-pull: the login --registry-login-file gave (redacted)`. Without a login, the
  release's own registry is read with the pull account (its password from the variable, else the
  one baked into the installer); `--image-pull-login` on that host stays refused, the refusal
  naming `--registry-login-file` as the way to give this release its own login.
- `uninstall` removes the release and what the installer made beside it: `helm uninstall
  <release> --wait`, then the provision Job `<release>-stowage` (`kubectl delete
  --cascade=foreground --wait`), the provision hook's RoleBinding, Role and ServiceAccount
  `<release>-stowage-provision`, and the Secrets `<release>-stowage-pull`, `<release>-stowage-provision`,
  `<release>-stowage-files`, `<release>-stowage-secret-files` and `<release>-stowage`. It deletes only an object whose labels say this installer made it for this
  release (`app.kubernetes.io/managed-by: stowage`, `app.kubernetes.io/instance: <release>`); one of
  those names another tool made is kept and named. It takes any release a chart Stowage published
  (one whose values hold `stowage.release`), whatever its project name or version, so it removes a
  release an older installer made, and moving a release to another registry or project name is an
  uninstall then an install; another release is refused, naming `helm uninstall`. The data:
  - The release's PersistentVolumeClaims (as `reset-db` finds them) are deleted only with `--data`,
    or when the operator answers so on a terminal ("Yes, and keep the data" or "Yes, and delete the
    data"; default no); `--yes` never asks and keeps them.
  - `helm uninstall` itself deletes the claims the chart makes (not its StatefulSets' claims, nor one
    marked `helm.sh/resource-policy: keep`): when the chart makes one, `uninstall` without `--data`
    is refused (`the chart of release R makes the PersistentVolumeClaims …, which helm uninstall
    deletes with it`), and a terminal offers only deleting the data.
  - Data kept keeps the Secrets that answer for it: `<release>-stowage` and
    `<release>-stowage-secret-files` (the values it was made with, a database's password among
    them) and `<release>-stowage-provision` (what the provision
    hook returned). `k8s install` of the release then takes the data back with them, as it takes
    a Secret an install left. Data is kept when its claims are not deleted, when the chart keeps
    one (`helm.sh/resource-policy: keep`, `--data` or not), and when helm no longer knows the
    release. `kept:` names the `kubectl delete persistentvolumeclaims` and `kubectl delete secret`
    that remove them later (the release is gone then, so a second `uninstall` cannot tell its
    claims) — like every `kubectl` command a message prints, with the flags the run's own kubectl
    commands take: `--namespace NS`, and `--context C` when `--kube-context` is given; an `uninstall` that finds nothing but those Secrets is refused, naming them.
  - A release helm no longer knows (gone, or `uninstalled` with its history kept) has its other
    objects deleted all the same, its claims untold (none deleted, `--data` or not); nothing of it
    at all is refused (`no release R in NS, and nothing <short>-stow made for it
    there`), and so is one whose names hold only another tool's objects, naming them (`…; another
    tool made secret R-stowage`).

  It prints `release R in NS is uninstalled` (`… was uninstalled already: what the installer left of
  it is deleted` when helm no longer knew it), then `kept:` and what it kept, each with the
  `kubectl` that deletes it later: the claims and Secrets of the data, the claims the chart keeps,
  another tool's objects, and the namespace, always kept. It asks on a terminal (default no); without one, or with `--no-input`,
  it refuses unless `--yes`. `--dry-run` prints what a run would delete and keep, and changes
  nothing.
- `--registry-ca FILE` (on `install`, `upgrade`, `reset-db` and `provision`; certificates only, as for Docker) makes the
  installer's reads of the registry (the chart, `upgrade --version`, the release manifest the hook's Job reads) trust that CA besides the
  system's, for that run: it is not recorded. The cluster's nodes pull the images and must trust
  the CA already — that is the cluster owner's (the container runtime's registry configuration
  on each node), not the installer's.
- `--dry-run` checks everything and pulls the chart, then prints the namespace it would create,
  the Secret values it would add or change (secrets `<redacted>`), the installer's values file,
  the helm command and, with a hook, `then the provision hook, as the Job <release>-stowage (the
  installer image …)`, and changes nothing.
- The chart is checked against the digest the release the installer carries records; `upgrade
  --version` checks the fetched release's signature first, with the keys this `<short>-stow`
  carries that the release in the cluster still lists (`stowage.publicKeys`), and refuses to run
  when none is left: `release R in N trusts signing keys this <short>-stow does not carry`.
