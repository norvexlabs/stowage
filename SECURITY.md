# Security policy

## Reporting a vulnerability

Report a vulnerability privately, through this repository's **Security** tab → **Report a
vulnerability**. Never report one in a public issue, discussion or pull request.

A useful report gives:

- the release you tested;
- what an attacker needs, and what they gain;
- the steps to reproduce it.

We acknowledge the report and agree a disclosure date with you. Once a fixed release is out, we
publish a security advisory that credits you, unless you ask us not to.

## Supported versions

Stowage is released continuously, with no long-term support line. A security fix ships, free of
charge, in a new release; earlier releases are not patched. Use the latest release.

## Verifying a release

Each release carries `stowage-linux-amd64`, its SBOM `stowage-linux-amd64.spdx.json` (SPDX),
`SHA256SUMS`, and `SHA256SUMS.sigstore.json`: the checksums signed keyless by this repository's
release workflow from the release's tag (ECDSA P-384, SHA-384). Check them with cosign v3, then
the files against them:

```sh
cosign verify-blob SHA256SUMS --bundle SHA256SUMS.sigstore.json \
  --certificate-identity https://github.com/norvexlabs/stowage/.github/workflows/release.yml@refs/tags/v<x.y.z> \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum -c SHA256SUMS
```

The release also carries a build provenance attestation:

```sh
gh attestation verify stowage-linux-amd64 --repo norvexlabs/stowage \
  --signer-workflow norvexlabs/stowage/.github/workflows/release.yml --source-ref refs/tags/v<x.y.z>
```

Before each release, the components Stowage supplies to a project's releases are scanned and
refused on a fixable high or critical vulnerability. A project's own releases carry an SBOM and a
VEX per artifact, which `stowage audit` and its installer's `audit` check
([docs/publisher.md](docs/publisher.md)).

## Scope

This policy covers what this repository ships: the `stowage` command, the installers it builds into
a project's releases, and the images it builds from its own recipes (the front, the backup runner,
the scanner). A vulnerability in a third-party component (a base image, a dependency, Caddy, rclone,
grype, Kairos) goes to that component's maintainers; tell us too if a release of ours ships it.
