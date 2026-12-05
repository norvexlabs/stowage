package tofupkg

import "regexp"

// Format names how a package is made (the files read, the zip written, the modules vendored): a
// change to any of them changes it, so a package made the old way is made again.
const Format = "1"

// ModuleRef is an OCI module package pinned by digest: <host>/<repository>@sha256:<64 hex>.
var ModuleRef = regexp.MustCompile(`^[a-z0-9.-]+(:[0-9]+)?/[a-z0-9._/-]+@sha256:[0-9a-f]{64}$`)
