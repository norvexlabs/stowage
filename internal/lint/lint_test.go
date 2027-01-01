package lint

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/norvexlabs/stowage/internal/helm"
	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/testutil"
)

var now = time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)

const (
	specFile    = "stowage.yaml"
	composeFile = "deploy/compose.yaml"
	// provisionEnv is examples/full's ConfigMap for the provision hook.
	provisionEnv = "deploy/chart/templates/provision-env.yaml"
)

func run(t *testing.T, root string) *Result {
	t.Helper()
	res, err := Run(root, filepath.Join(root, specFile), now)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func errorsOf(r *Result) []string {
	var out []string
	for _, f := range r.Findings {
		if f.Severity == Error {
			out = append(out, f.String())
		}
	}
	return out
}

// The positive control every negative case below depends on: the unmodified examples are clean.
// The full example uses every spec key, so a rule that misfires on a valid key fails here.
func TestExamplesAreClean(t *testing.T) {
	for name, version := range map[string]string{"minimal": "1.0.0", "full": "2026.10.1", "stateless": "1.0.0"} {
		t.Run(name, func(t *testing.T) {
			res := run(t, testutil.CopyExample(t, name))
			if errs := errorsOf(res); len(errs) > 0 {
				t.Fatalf("%s example has errors:\n%s", name, strings.Join(errs, "\n"))
			}
			// Warnings too: a key the examples use that lint stops counting shows as one.
			for _, f := range res.Findings {
				t.Errorf("%s example: %s", name, f)
			}
			if res.Version != version {
				t.Errorf("Version = %q, want %q", res.Version, version)
			}
		})
	}
}

// lint.accept: an acceptance in force takes a warning out of the findings into Accepted; one
// expired leaves it warned and is warned of; one expiring soon is warned of; one matching no
// warning (another where, another text, or an error's) says to remove it; an error is never
// accepted.
func TestAcceptedWarnings(t *testing.T) {
	t.Parallel()
	const spare = "  spare: { ref: \"postgres:18-alpine@sha256:5a7b763f3942d5a6fb42d1d966db8b86de69dfb6ebe7a95670231bc110622a9d\" }\n"
	setup := func(t *testing.T, accept string) *Result {
		root := testutil.CopyExample(t, "minimal")
		testutil.Edit(t, root, specFile, "\nstack:\n", spare+"\nstack:\n")
		testutil.Edit(t, root, specFile, "\nimages:\n", "\nlint: { accept: lint-accept.yaml }\n\nimages:\n")
		if err := os.WriteFile(filepath.Join(root, "lint-accept.yaml"), []byte(accept), 0o644); err != nil {
			t.Fatal(err)
		}
		return run(t, root)
	}
	strs := func(r *Result) (out []string) {
		for _, f := range r.Findings {
			out = append(out, f.String())
		}
		return out
	}
	const entry = "- { where: images.spare, text: used by no compose service, reason: kept for the restore drill, expires: %s }\n"
	r := setup(t, fmt.Sprintf(entry, "2026-12-31"))
	if len(r.Findings) != 0 || len(r.Accepted) != 1 || r.Accepted[0].Where != "images.spare" || r.Accepted[0].Reason != "kept for the restore drill" ||
		r.Accepted[0].String() != "accepted: images.spare: used by no compose service and no hook (kept for the restore drill; until 2026-12-31)" {
		t.Fatalf("in force: %v %v", strs(r), r.Accepted)
	}
	r = setup(t, fmt.Sprintf(entry, "2026-10-07"))
	if got := strs(r); len(r.Accepted) != 0 || !slices.Equal(got, []string{"warning: images.spare: used by no compose service and no hook",
		`warning: lint.accept: lint-accept.yaml: acceptance of images.spare ("used by no compose service") expired on 2026-10-07: the warning counts again; renew it, fix the warning, or remove it`}) {
		t.Fatalf("expired: %q", got)
	}
	// The last day still holds; within 30 days it is noted.
	r = setup(t, fmt.Sprintf(entry, "2026-10-08"))
	if got := strs(r); len(r.Accepted) != 1 || len(got) != 1 || !strings.Contains(got[0], "expires on 2026-10-08, within 30 days: renew it or fix the warning before then") {
		t.Fatalf("its last day: %q", got)
	}
	if r = setup(t, fmt.Sprintf(entry, "2026-11-08")); len(r.Accepted) != 1 || len(r.Findings) != 0 {
		t.Fatalf("31 days ahead: %q", strs(r))
	}
	for name, accept := range map[string]string{
		"another where": "- { where: images.api, text: used by no, reason: r, expires: 2026-12-31 }\n",
		"another text":  "- { where: images.spare, text: used by a hook, reason: r, expires: 2026-12-31 }\n",
		"an error":      "- { where: lint.accept, text: matches no warning, reason: r, expires: 2026-12-31 }\n",
	} {
		r := setup(t, accept)
		got := strs(r)
		if len(r.Accepted) != 0 || len(got) != 2 || got[0] != "warning: images.spare: used by no compose service and no hook" || !strings.Contains(got[1], "matches no warning: correct its where or text") {
			t.Errorf("%s: %q", name, got)
		}
	}
	for accept, want := range map[string]string{
		"- { where: images.spare, text: x, expires: 2026-12-31 }\n":                               "entry 1 (images.spare (\"x\")): reason is required",
		"- { where: images.spare, reason: r, expires: 2026-12-31 }\n":                             "entry 1 (images.spare): text is required",
		"- { text: x, reason: r, expires: 2026-12-31 }\n":                                         "entry 1: where is required",
		"- { where: images.spare, text: x, reason: r, expires: 31/12/2026 }\n":                    `expires "31/12/2026": a date, YYYY-MM-DD`,
		"- { where: images.spare, text: x, reason: r, expires: 2027-10-09 }\n":                    "expires 2027-10-09: more than a year ahead",
		"- { where: images.spare, text: x, reason: r, expires: 2026-12-31, until: x }\n":          "field until not found",
		strings.Repeat("- { where: images.spare, text: x, reason: r, expires: 2026-12-31 }\n", 2): `entry 2: images.spare ("x") is listed twice (entry 1)`,
	} {
		r := setup(t, accept)
		if errs := errorsOf(r); len(errs) != 1 || !strings.HasPrefix(errs[0], "error: lint.accept: lint-accept.yaml: ") || !strings.Contains(errs[0], want) {
			t.Errorf("%q: %q", accept, errs)
		}
	}
	// An entry matching an error accepts nothing: the error stays, and the entry matches no warning.
	root := testutil.CopyExample(t, "minimal")
	testutil.Edit(t, root, specFile, "\nname: notes\n", "\nname: Notes\n")
	testutil.Edit(t, root, specFile, "\nimages:\n", "\nlint: { accept: lint-accept.yaml }\n\nimages:\n")
	testutil.Write(t, root, "lint-accept.yaml", "- { where: name, text: must be 2–40 lowercase, reason: r, expires: 2026-12-31 }\n")
	if r := run(t, root); len(r.Accepted) != 0 || len(errorsOf(r)) != 1 || !strings.Contains(errorsOf(r)[0], "error: name: ") ||
		!slices.ContainsFunc(strs(r), func(f string) bool {
			return strings.Contains(f, "acceptance of name") && strings.Contains(f, "matches no warning")
		}) {
		t.Errorf("an error: %q, accepted %v", strs(r), r.Accepted)
	}
	// A year ahead to the day holds.
	if r = setup(t, fmt.Sprintf(entry, "2027-10-08")); len(errorsOf(r)) != 0 || len(r.Accepted) != 1 {
		t.Errorf("a year ahead: %q", strs(r))
	}
	root = testutil.CopyExample(t, "minimal")
	testutil.Edit(t, root, specFile, "\nimages:\n", "\nlint: { accept: missing.yaml }\n\nimages:\n")
	if errs := errorsOf(run(t, root)); len(errs) != 1 || !strings.Contains(errs[0], "lint.accept") {
		t.Errorf("a missing file: %q", errs)
	}
}

// A secret the database reads, given both rotation and replace, is told so once: the rotation's
// refusal, beside the one of keeping both.
func TestARotatedReplacedDatabaseSecretIsToldOnce(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "{ key: POSTGRES_PASSWORD,       gen: pass18 }", "{ key: POSTGRES_PASSWORD,       gen: pass18, rotation: true, replace: true }")
	n := 0
	for _, e := range errorsOf(run(t, root)) {
		if strings.Contains(e, "is read by the database's service postgres") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("told %d times", n)
	}
}

// A handoff's step may list a file input and a secret delivered as a file: it gets each as its file.
func TestAHandoffStepListsItsFiles(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "cmd: [handoff.py, issue], env: []", "cmd: [handoff.py, issue], env: [API_CA_BUNDLE, ENCRYPTION_KEY]")
	if errs := errorsOf(run(t, root)); len(errs) > 0 {
		t.Fatalf("errors:\n%s", strings.Join(errs, "\n"))
	}
}

// A file input may be advanced: its file is written all the same, empty while nothing gives it.
func TestAFileInputMayBeAdvanced(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "type: pem, optional: true", "type: pem, advanced: true, optional: true")
	if errs := errorsOf(run(t, root)); len(errs) > 0 {
		t.Fatalf("errors:\n%s", strings.Join(errs, "\n"))
	}
}

// An input a finish check alone reads is read.
func TestAFinishCheckReadsItsInputs(t *testing.T) {
	t.Parallel()
	for env, warned := range map[string]bool{"[INTERNAL_SERVICE_SECRET, NEEDLE]": false, "[INTERNAL_SERVICE_SECRET]": true} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, "cmd: [rotation.py], env: [INTERNAL_SERVICE_SECRET]", "cmd: [rotation.py], env: "+env)
		testutil.Edit(t, root, specFile, "\ninputs:\n", "\ninputs:\n  - { key: NEEDLE, prompt: n, optional: true }\n")
		var b strings.Builder
		for _, p := range run(t, root).Findings {
			fmt.Fprintln(&b, p)
		}
		if strings.Contains(b.String(), "NEEDLE") != warned {
			t.Errorf("env %s: NEEDLE reported is %v, want %v:\n%s", env, !warned, warned, b.String())
		}
	}
}

func TestRegistryPrefixes(t *testing.T) {
	t.Parallel()
	for p, ok := range map[string]bool{
		"ghcr.io/acme/notes": true, "registry.lan:5000/app": true, "[fd00::1]:5000/app": true, "[::1]/app": true,
		"[fd00::1": false, "[g::1]/app": false, "fd00::1:5000/app": false, "[]/app": false, "Ghcr.io/acme": false,
	} {
		if prefixRe.MatchString(p) != ok {
			t.Errorf("%s: want %v", p, ok)
		}
	}
}

func TestEachRuleFires(t *testing.T) {
	type edit struct{ file, old, new string }
	cases := []struct {
		name  string
		edits []edit
		write map[string]string
		want  string
	}{
		{"bad name", []edit{{specFile, "\nname: notes\n", "\nname: Notes\n"}}, nil, "name:"},
		{"version latest", []edit{{specFile, "scheme: { provider: semver }", "scheme: { provider: regex, pattern: \"(?P<n>[a-z0-9.]+)\", order: [\"n:str\"] }"}}, map[string]string{"VERSION": "latest\n", "changes/latest.md": "- x\n"}, "version.source: version latest is the word stowage resolve and fetch take"},
		{"untracked of a ref", []edit{{specFile, "postgres: { ref: ", "postgres: { untracked: [{ path: api/x.bin }], ref: "}}, nil, "images.postgres: ref and build fields are exclusive"},
		{"handoff bad name", []edit{{specFile, "  - name: second-site\n", "  - name: Second\n"}}, nil, "handoffs[0].name"},
		{"handoff long name", []edit{{specFile, "  - name: second-site\n", "  - name: aaaaaaaaaaaaaaaaaaaaaaaaa\n"}}, nil, "at most 24 characters"},
		{"handoff twice", []edit{{specFile, "handoffs:", "handoffs:\n  - { name: second-site, for: notes, run: { image: api, cmd: [x], env: [] }, gives: [A] }"}}, nil, "the name of another handoff"},
		{"handoff bad for", []edit{{specFile, "    for: notes\n", "    for: Not_A_Name\n"}}, nil, "handoffs[0].for"},
		{"handoff ask key", []edit{{specFile, "key: SITE_ADMIN", "key: STOWAGE_ADMIN"}}, nil, "handoffs[0].ask[0].key"},
		{"handoff ask an input", []edit{{specFile, "key: SITE_ADMIN", "key: ADMIN_EMAIL"}}, nil, "the run receives it through its env"},
		{"handoff ask twice", []edit{{specFile, "ask: [{ key: SITE_ADMIN, prompt: \"The second site's administrator\" }]", "ask: [{ key: SITE_ADMIN, prompt: a }, { key: SITE_ADMIN, prompt: b }]"}}, nil, "is asked twice"},
		{"handoff ask prompt", []edit{{specFile, "prompt: \"The second site's administrator\"", "prompt: \"\""}}, nil, "handoffs[0].ask[0].prompt"},
		{"handoff run image", []edit{{specFile, "run: { image: api, cmd: [notes-api, kit-issue]", "run: { image: nope, cmd: [notes-api, kit-issue]"}}, nil, "handoffs[0].run.image"},
		{"handoff run cmd", []edit{{specFile, "cmd: [notes-api, kit-issue]", "cmd: []"}}, nil, "handoffs[0].run.cmd"},
		{"handoff run env", []edit{{specFile, "cmd: [notes-api, kit-issue], env: []", "cmd: [notes-api, kit-issue], env: [NOPE]"}}, nil, "handoffs[0].run.env[0]"},
		{"handoff run env twice", []edit{{specFile, "cmd: [notes-api, kit-issue], env: []", "cmd: [notes-api, kit-issue], env: [ADMIN_EMAIL, ADMIN_EMAIL]"}}, nil, "is listed twice"},
		{"handoff check image", []edit{{specFile, "check: { image: api,", "check: { image: nope,"}}, nil, "handoffs[0].check.image"},
		{"schema compat env missing", []edit{{specFile, "    env: []                                                    # it reads no input, secret or safe default\n", ""}}, nil, "database.schema_compat: env is required: the keys of the inputs, secrets and safe defaults the command reads ([] for none)"},
		{"schema compat env not recorded", []edit{{specFile, "    env: []                                                    # it reads", "    env: [ADMIN_EMAIL, API_URL]                                # it reads"}}, nil, "database.schema_compat.env[1]: API_URL is no input, secret or safe default (the URLs and the values Stowage provides it receives without asking)"},
		{"schema compat env twice", []edit{{specFile, "    env: []                                                    # it reads", "    env: [ADMIN_EMAIL, ADMIN_EMAIL]                            # it reads"}}, nil, "database.schema_compat: env: ADMIN_EMAIL is listed twice"},
		{"health command env missing", []edit{{specFile, "  provider: http-status\n  service: api\n  port: 8000\n  path: /healthz/ready\n  expect: 200\n", "  provider: command\n  image: api\n  cmd: [notes-api, ready]\n"}}, nil, "health: env is required"},
		{"health command env not recorded", []edit{{specFile, "  provider: http-status\n  service: api\n  port: 8000\n  path: /healthz/ready\n  expect: 200\n", "  provider: command\n  image: api\n  cmd: [notes-api, ready]\n  env: [SESSION_SECRET, NOPE]\n"}}, nil, "health.env[1]: NOPE is no input, secret or safe default"},
		{"backup command env not recorded", []edit{{specFile, "  provider: pg-age-rclone\n  profiles: { full: all }\n  volumes: [uploads]", "  provider: command\n  image: api\n  cmd: [notes-api, backup]\n  env: [NOPE]\n"}}, nil, "backup.env[0]: NOPE is no input, secret or safe default"},
		{"handoff gives nothing", []edit{{specFile, "    gives: [ADMIN_EMAIL]\n", ""}}, nil, "handoffs[0].gives"},
		{"handoff gives what it asks", []edit{{specFile, "gives: [ADMIN_EMAIL]", "gives: [SITE_ADMIN]"}}, nil, "is what the handoff asks"},
		{"handoff gives the install's", []edit{{specFile, "gives: [ADMIN_EMAIL]", "gives: [STOWAGE_X]"}}, nil, "is not a key a step's stdout may give"},
		{"handoff gives twice", []edit{{specFile, "gives: [ADMIN_EMAIL]", "gives: [A, A]"}}, nil, "is listed twice"},
		{"handoff gives a TLS key", []edit{{specFile, "gives: [ADMIN_EMAIL]", "gives: [KIT_TLS_NOPE]"}}, nil, "KIT_TLS_ is for"},
		{"handoff half a cert", []edit{{specFile, "gives: [ADMIN_EMAIL]", "gives: [KIT_TLS_CERT]"}}, nil, "given together"},
		{"handoff a key alone", []edit{{specFile, "gives: [ADMIN_EMAIL]", "gives: [KIT_TLS_KEY]"}}, nil, "given together"},
		{"handoff CA alone", []edit{{specFile, "gives: [ADMIN_EMAIL]", "gives: [KIT_TLS_CA]"}}, nil, "which it does not give"},
		{"k8s schema without sql", []edit{{specFile, "kubernetes: { chart: deploy/chart, postgres_modes: [external, cnpg] }", "kubernetes: { chart: deploy/chart, postgres_modes: [external, cnpg], schema: { url_env: DATABASE_URL, image: postgres } }"}}, nil, "shapes.kubernetes.schema: needs a database whose schema_compat provider is sql"},
		{"bad requires", []edit{{specFile, `requires: ">=0.1 <1"`, `requires: "~0.1"`}}, nil, "stowage.requires: \"~0.1\": a comparator starts with"},
		{"lock outside requires", []edit{{specFile, `requires: ">=0.1 <1"`, `requires: ">0.1"`}}, nil, "pins stowage 0.1.0, which stowage.requires (>0.1) does not accept"},
		{"bad short name", []edit{{specFile, "\nname: notes\n", "\nname: notes\nshort_name: No\n"}}, nil, "short_name:"},
		{"stowage short name", []edit{{specFile, "\nname: notes\n", "\nname: notes\nshort_name: stowage-notes\n"}}, nil, "keeps for Stowage's own files"},
		{"compose build", []edit{{composeFile, "image: ${STOWAGE_IMAGE_WEB}", "image: ${STOWAGE_IMAGE_WEB}\n    build: ./web"}}, nil, "build: is forbidden"},
		{"compose name", []edit{{composeFile, "services:", "name: notes\nservices:"}}, nil, "top-level name"},
		{"compose links not a list", []edit{{composeFile, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    image: ${STOWAGE_IMAGE_API}\n    links: postgres\n"}}, nil, "deploy/compose.yaml: services.api.links: is not a list"},
		{"extends another file", []edit{{composeFile, "  web:\n    image: ${STOWAGE_IMAGE_WEB}\n", "  web:\n    extends: { file: base.yaml, service: api }\n"}}, nil, "services.web.extends: file: names another compose file"},
		{"extends unknown service", []edit{{composeFile, "  web:\n    image: ${STOWAGE_IMAGE_WEB}\n", "  web:\n    extends: www\n"}}, nil, `services.web.extends: extends "www", which is not a service`},
		{"extends loop", []edit{{composeFile, "  web:\n    image: ${STOWAGE_IMAGE_WEB}\n", "  web:\n    extends: { service: web }\n"}}, nil, "extends loops: web → web"},
		{"extends loop reached from outside", []edit{{composeFile, "  web:\n    image: ${STOWAGE_IMAGE_WEB}\n", "  web:\n    image: ${STOWAGE_IMAGE_WEB}\n  x:\n    extends: y\n  y:\n    extends: x\n  a:\n    extends: x\n"}}, nil, "services.x.extends: extends loops: x → y → x"},
		{"extends joins the base's ports", []edit{{composeFile, "  web:\n    image: ${STOWAGE_IMAGE_WEB}\n", "  base:\n    image: ${STOWAGE_IMAGE_WEB}\n    ports: [\"127.0.0.1:1:1\", \"5432:5432\"]\n  web:\n    extends: base\n    image: ${STOWAGE_IMAGE_WEB}\n    ports: [\"127.0.0.1:9000:9000\"]\n"}}, nil, "services.web.ports: the VM's firewall"},
		{"extends inherits a literal image", []edit{{composeFile, "  web:\n    image: ${STOWAGE_IMAGE_WEB}\n", "  base:\n    image: nginx:latest\n  web:\n    extends: base\n"}}, nil, "services.web.image"},
		{"literal image", []edit{{composeFile, "image: ${STOWAGE_IMAGE_WEB}", "image: nginx:latest"}}, nil, "single deployment point"},
		{"image var of unknown key", []edit{{composeFile, "image: ${STOWAGE_IMAGE_WEB}", "image: ${STOWAGE_IMAGE_NOPE}"}}, nil, "for a key of images"},
		{"safe default relaxed", []edit{{composeFile, "${SECURE_COOKIES:-true}", "${SECURE_COOKIES:-false}"}}, nil, "${SECURE_COOKIES:-true}"},
		{"safe default without default", []edit{{composeFile, "${SECURE_COOKIES:-true}", "${SECURE_COOKIES}"}}, nil, "${SECURE_COOKIES:-true}"},
		{"safe default unused", []edit{{composeFile, "      SECURE_COOKIES: ${SECURE_COOKIES:-true}\n", ""}}, nil, "not used in"},
		{"undeclared variable", []edit{{composeFile, "${LOG_LEVEL:-info}", "${LOG_LEVEL}"}}, nil, "${LOG_LEVEL} has no default"},
		{"unknown STOWAGE_ var", []edit{{composeFile, "${LOG_LEVEL:-info}", "${STOWAGE_NOPE:-x}"}}, nil, "not a variable Stowage provides"},
		{"reserved image key", []edit{{specFile, "  web: { context: web", "  release: { context: web"}, {composeFile, "${STOWAGE_IMAGE_WEB}", "${STOWAGE_IMAGE_RELEASE}"}}, nil, "is reserved"},
		{"backup image key", []edit{{specFile, "  web: { context: web", "  backup: { context: web"}, {composeFile, "${STOWAGE_IMAGE_WEB}", "${STOWAGE_IMAGE_BACKUP}"}}, nil, `"backup" is reserved`},
		{"opentofu image key", []edit{{specFile, "  web: { context: web", "  opentofu: { context: web"}, {composeFile, "${STOWAGE_IMAGE_WEB}", "${STOWAGE_IMAGE_OPENTOFU}"}}, nil, `"opentofu" is reserved`},
		{"chown image key", []edit{{specFile, "  web: { context: web", "  chown: { context: web"}, {composeFile, "${STOWAGE_IMAGE_WEB}", "${STOWAGE_IMAGE_CHOWN}"}}, nil, `"chown" is reserved`},
		{"front image key", []edit{{specFile, "  web: { context: web", "  front: { context: web"}, {composeFile, "${STOWAGE_IMAGE_WEB}", "${STOWAGE_IMAGE_FRONT}"}}, nil, `"front" is reserved`},
		{"unpinned ref", []edit{{specFile, "postgres:18-alpine@sha256:5a7b763f3942d5a6fb42d1d966db8b86de69dfb6ebe7a95670231bc110622a9d", "postgres:17-alpine"}}, nil, "pinned by digest"},
		{"missing dockerfile", []edit{{specFile, "dockerfile: web/Dockerfile", "dockerfile: web/Nope"}}, nil, "web/Nope"},
		{"missing input", []edit{{specFile, "inputs: [web/]", "inputs: [nope/]"}}, nil, "nope/"},
		{"route upstream not a service", []edit{{specFile, "upstream: web:8080", "upstream: www:8080"}}, nil, `service "www"`},
		{"portal names no route", []edit{{specFile, "portal: app", "portal: home"}}, nil, "names no route"},
		{"duplicate domain", []edit{{specFile, "domain_input: API_DOMAIN", "domain_input: APP_DOMAIN"}}, nil, "front.routes[1].domain_input: app serves every path of APP_DOMAIN already: routes of one domain differ by their path"},
		{"duplicate path", []edit{{specFile, "domain_input: API_DOMAIN,", "domain_input: APP_DOMAIN, path: /api,"}, {specFile, "domain_input: APP_DOMAIN, upstream: web:8080", "domain_input: APP_DOMAIN, path: /api, upstream: web:8080"}}, nil, "front.routes[1].path: app serves /api of APP_DOMAIN already"},
		{"paths of one case", []edit{{specFile, "domain_input: API_DOMAIN,", "domain_input: APP_DOMAIN, path: /API,"}, {specFile, "domain_input: APP_DOMAIN, upstream: web:8080", "domain_input: APP_DOMAIN, path: /api, upstream: web:8080"}}, nil, "front.routes[1].path: app serves /API of APP_DOMAIN already"},
		{"https on 80", []edit{{specFile, "loopback_ports:", "http_port: 8080\n  https_port: 80\n  loopback_ports:"}}, nil, "front.https_port: 80 is the front's plain HTTP port in its container"},
		{"path not absolute", []edit{{specFile, "domain_input: API_DOMAIN,", "domain_input: APP_DOMAIN, path: api,"}}, nil, `front.routes[1].path: "api" is not a path prefix`},
		{"path trailing slash", []edit{{specFile, "domain_input: API_DOMAIN,", "domain_input: APP_DOMAIN, path: /api/,"}}, nil, `"/api/" is not a path prefix`},
		{"path root", []edit{{specFile, "domain_input: API_DOMAIN,", "domain_input: APP_DOMAIN, path: /,"}}, nil, `"/" is not a path prefix`},
		{"path wildcard", []edit{{specFile, "domain_input: API_DOMAIN,", "domain_input: APP_DOMAIN, path: /api*,"}}, nil, `"/api*" is not a path prefix`},
		{"path dot segment", []edit{{specFile, "domain_input: API_DOMAIN,", "domain_input: APP_DOMAIN, path: /api/..,"}}, nil, `"/api/.." is not a path prefix`},
		{"client_auth on a shared domain", []edit{{specFile, "domain_input: API_DOMAIN,", "domain_input: APP_DOMAIN, path: /api, client_auth: true,"}}, nil, "front.routes[1].client_auth: APP_DOMAIN is shared with another route"},
		{"unknown tls mode", []edit{{specFile, "tls_modes: [acme, byo, internal, none]", "tls_modes: [acme, letsencrypt]"}}, nil, "unknown mode"},
		{"health service missing", []edit{{specFile, "  service: api\n  port: 8000", "  service: backend\n  port: 8000"}}, nil, `service "backend"`},
		{"health bad path", []edit{{specFile, "path: /healthz/ready", "path: healthz"}}, nil, "must start with /"},
		{"database service missing", []edit{{specFile, "  service: postgres\n  name: notes", "  service: pg\n  name: notes"}}, nil, `service "pg"`},
		{"reset unknown volume", []edit{{specFile, "reset: [postgres, uploads]", "reset: [postgres, cache]"}}, nil, "not a data volume"},
		{"unknown secret generator", []edit{{specFile, "gen: pass18", "gen: pass99"}}, nil, "unknown generator"},
		{"duplicate key", []edit{{specFile, "key: SESSION_SECRET", "key: POSTGRES_PASSWORD"}}, nil, "already declared"},
		{"reserved prefix", []edit{{specFile, "key: ADMIN_EMAIL", "key: STOWAGE_ADMIN"}}, nil, "reserved"},
		{"lint accept file missing", []edit{{specFile, "\nimages:\n", "\nlint: { accept: lint-accept.yaml }\n\nimages:\n"}}, nil, "lint.accept"},
		{"lint accept without reason", []edit{{specFile, "\nimages:\n", "\nlint: { accept: lint-accept.yaml }\n\nimages:\n"}},
			map[string]string{"lint-accept.yaml": "- { where: images.api, text: x, expires: 2026-12-31 }\n"}, "lint.accept: lint-accept.yaml: entry 1 (images.api (\"x\")): reason is required"},
		{"lint accept for good", []edit{{specFile, "\nimages:\n", "\nlint: { accept: lint-accept.yaml }\n\nimages:\n"}},
			map[string]string{"lint-accept.yaml": "- { where: images.api, text: x, reason: r, expires: 2099-01-01 }\n"}, "expires 2099-01-01: more than a year ahead"},
		// held- names the content a retired tag left: a channel's tags never start with it.
		{"held tag prefix", []edit{{specFile, `tag: "beta-{v}"`, `tag: "held-{v}"`}}, nil, "held-"},
		{"secret input with default", []edit{{specFile, `prompt: "Administrator email", required: true`, `prompt: "x", secret: true, default: "y"`}}, nil, "secret input"},
		{"provision image unknown", []edit{{specFile, "    image: api\n    cmd: [notes-api, create-admin]", "    image: tools\n    cmd: [notes-api, create-admin]"}}, nil, "not an images key"},
		{"schema compat unknown key", []edit{{specFile, "    image: api                                                 # runs inside the api image", "    image: api\n    shell: true"}}, nil, "shell"},
		{"push none", []edit{{specFile, "push: { provider: docker-config }", "push: { provider: none }"}}, nil, "publishing needs credentials"},
		{"prefix with scheme", []edit{{specFile, "prefix: ghcr.io/acme/notes", "prefix: https://ghcr.io/acme/notes"}}, nil, "no scheme"},
		{"bad channel template", []edit{{specFile, `beta:   { tag: "beta-{v}", mutable: true }                 # a suffix would collide with SemVer pre-releases`, `beta:   { tag: "beta", mutable: true }`}}, nil, "{v} exactly once"},
		{"channel tags collide", []edit{{specFile, `beta:   { tag: "beta-{v}", mutable: true }`, `beta:   { tag: "{v}-beta", mutable: true }`}}, nil, "also channel stable's tag for version 1.0.0-beta"},
		{"two latest", []edit{{specFile, `beta:   { tag: "beta-{v}", mutable: true }`, `beta:   { tag: "beta-{v}", mutable: true, latest: true }`}}, nil, "only one channel"},
		{"version not in scheme", nil, map[string]string{"VERSION": "v1\n"}, "MAJOR.MINOR.PATCH"},
		{"no changelog section", nil, map[string]string{"VERSION": "1.1.0\n"}, "no section for the current version 1.1.0"},
		{"chart without Chart.yaml", []edit{{specFile, "chart: deploy/chart", "chart: api"}}, nil, "Chart.yaml"},
		{"chart values reserved key", nil, map[string]string{"deploy/chart/values.yaml": "stowage: {}\n"}, "shapes.kubernetes.chart: deploy/chart: values.yaml: the key stowage is reserved"},
		{"chart apiVersion v1", []edit{{"deploy/chart/Chart.yaml", "apiVersion: v2", "apiVersion: v1"}}, nil, "shapes.kubernetes.chart: deploy/chart: Chart.yaml: apiVersion"},
		{"chart library", nil, map[string]string{"deploy/chart/Chart.yaml": "apiVersion: v2\nname: notes\ntype: library\n"}, "library chart cannot be installed"},
		{"chart dependency not vendored", nil, map[string]string{"deploy/chart/Chart.yaml": "apiVersion: v2\nname: notes\ndependencies:\n  - name: db\n    version: 1.0.0\n"}, "dependencies db are not vendored"},
		{"chart values not extendable", nil, map[string]string{"deploy/chart/values.yaml": "{web: {replicas: 1}}\n"}, "adding the stowage block"},
		{"unknown disk format", []edit{{specFile, "disk_formats: [qcow2]", "disk_formats: [vmdk]"}}, nil, "unknown format"},
		{"bad lock", nil, map[string]string{"stowage.lock": "stowage: 1.0.0\nruntime: {}\n"}, "field runtime not found"},
		{"backup command on the VM", []edit{{specFile, "  provider: pg-age-rclone\n  profiles: { full: all }\n  volumes: [uploads]", "  provider: command\n  image: api\n  cmd: [notes-api, backup]\n"}}, nil, "backup: a command backup runs nowhere on the kairos shape's VM, which runs pg-age-rclone and volumes-age-rclone backups only: declare one of them"},
		{"backup default profile", []edit{{specFile, "profiles: { full: all }", "profiles: { full: all, config: [users] }"}}, nil, "default_profile is required"},
		{"backup of the volumes alone", []edit{{specFile, "  provider: pg-age-rclone\n  profiles: { full: all }\n", "  provider: volumes-age-rclone\n"}}, nil, "backup: volumes-age-rclone leaves the database out, and the project declares one: pg-age-rclone backs it up with its volumes"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := testutil.CopyExample(t, "minimal")
			for _, e := range c.edits {
				testutil.Edit(t, root, e.file, e.old, e.new)
			}
			for f, content := range c.write {
				testutil.Write(t, root, f, content)
			}
			errs := errorsOf(run(t, root))
			for _, e := range errs {
				if strings.Contains(e, c.want) {
					return
				}
			}
			t.Fatalf("no error containing %q; got:\n%s", c.want, strings.Join(errs, "\n"))
		})
	}
}

// Every rule not reached from the minimal example, each by one mutation of the full example.
func TestEachRuleFiresOnFull(t *testing.T) {
	const sp, cp, hostAPI = specFile, composeFile, "host_api: { api: [status, sets] }"
	full := filepath.Join(testutil.RepoRoot(t), "examples", "full")
	kbase, kinit := testutil.KairosPin(t, full, "base"), testutil.KairosPin(t, full, "kairos_init")
	unpinned := func(ref string) string { r, _, _ := strings.Cut(ref, "@"); return r }
	type edit struct{ file, old, new string }
	cases := []struct {
		name  string
		edits []edit
		write map[string]string
		want  string
	}{
		{"table input a file", []edit{{sp, "default: observe, shapes: [docker, kairos] }", "default: observe, shapes: [docker, kairos], type: file }"}}, nil, "services.ingest.nftables.input: INGEST_POSTURE holds a file (type: file)"},
		{"opentofu dir missing", []edit{{sp, "dir: deploy/opentofu   #", "dir: deploy/nothere   #"}}, nil, "opentofu.dir: deploy/nothere does not exist"},
		{"opentofu dir key", []edit{{sp, "dir: deploy/opentofu   #", "dirs: deploy/opentofu   #"}}, nil, "field dirs not found"},
		{"opentofu root without lock", nil, map[string]string{"deploy/opentofu/k8s/main.tf": "output \"x\" { value = 1 }\n"}, "opentofu.dir: deploy/opentofu: k8s: no .terraform.lock.hcl"},
		{"opentofu root hashes", []edit{{"deploy/opentofu/docker/.terraform.lock.hcl", "    \"h1:9lTd6oWyfBDZlGoePTFsUlxEoKHE5hXViKYufAXwao0=\",\n", ""}}, nil, "docker: provider registry.opentofu.org/norvexlabs/stowage has 3 h1 hashes"},
		{"opentofu not a root", nil, map[string]string{"deploy/opentofu/notes/README.md": "notes\n"}, "notes: no .tf or .tofu file"},
		{"opentofu module by tag", []edit{{sp, "dir: deploy/opentofu   #", "modules: { vm: registry.example/x/vm:1.0 }\n  dir: deploy/opentofu   #"}}, nil, `opentofu.modules.vm: "registry.example/x/vm:1.0" is not an OCI module package by digest`},
		{"opentofu module name", []edit{{sp, "dir: deploy/opentofu   #", "modules: { Vm: registry.example/x/vm@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa }\n  dir: deploy/opentofu   #"}}, nil, "opentofu.modules.Vm:"},
		{"as_file rotation", []edit{{sp, "gen: hex32, rotation: true }", "gen: hex32, rotation: true, as_file: true }"}}, nil, "secrets[2].as_file: INTERNAL_SERVICE_SECRET rotates"},
		{"as_file no secret", []edit{{sp, `prompt: "Organisation name",        required: true }`, `prompt: "Organisation name",        required: true, as_file: true }`}}, nil, "as_file: ORG_NAME is no secret input"},
		{"as_file file input", []edit{{sp, "type: pem, optional: true }", "type: pem, optional: true, secret: true, as_file: true }"}}, nil, "as_file: API_CA_BUNDLE is a file input already: a service mounts ${STOWAGE_INPUT_FILE_API_CA_BUNDLE}"},
		{"as_file read as a variable", []edit{{cp, "      ENCRYPTION_KEY_FILE: /run/secrets/encryption_key", "      ENCRYPTION_KEY_FILE: /run/secrets/encryption_key\n      KEY: ${ENCRYPTION_KEY}"}}, nil, "${ENCRYPTION_KEY} is delivered as a file (as_file: true), never as a variable: mount ${STOWAGE_SECRET_FILE_ENCRYPTION_KEY}"},
		{"as_file var of no secret", []edit{{cp, "${STOWAGE_SECRET_FILE_ENCRYPTION_KEY}:/run", "${STOWAGE_SECRET_FILE_SESSION_SECRET}:/run"}}, nil, "STOWAGE_SECRET_FILE_SESSION_SECRET names no secret delivered as a file"},
		{"l4 tls udp", []edit{{sp, "      protocol: tcp\n      port: 17443", "      protocol: udp\n      port: 17443"}}, nil, "l4.routes[2].tls: the front terminates TLS over TCP alone"},
		{"l4 tls no mode", []edit{{sp, "tls_modes: [acme, dns-cloudflare, byo, internal, none]", "tls_modes: [none]"}}, nil, "l4.routes[2].tls: the front terminates TLS with the certificate of its TLS mode, and atlas offers none"},
		{"l4 tls domain name", []edit{{sp, "tls: { domain_input: ECHO_DOMAIN }", "tls: { domain_input: echo-domain }"}}, nil, `l4.routes[2].tls.domain_input: "echo-domain" is not an environment variable name`},
		{"l4 tls domain secret", []edit{{sp, "tls: { domain_input: ECHO_DOMAIN }", "tls: { domain_input: SEARCH_KEY }"}}, nil, "l4.routes[2].tls.domain_input: SEARCH_KEY is secret"},
		{"l4 tls same port on the VM", []edit{{sp, "      upstream: echo:17009", "      upstream: echo:17443"}}, nil, "where the front holds the route's port 17443 to terminate TLS"},
		{"l4 tls key", []edit{{sp, "tls: { domain_input: ECHO_DOMAIN }", "tls: { domain: ECHO_DOMAIN }"}}, nil, "field domain not found"},
		{"l4 tls alpn word", []edit{{sp, "tls: { domain_input: ECHO_DOMAIN }", `tls: { domain_input: ECHO_DOMAIN, alpn: ["my proto"] }`}}, nil, `l4.routes[2].tls.alpn[0]: "my proto" is not an ALPN protocol`},
		{"l4 tls alpn caddyfile", []edit{{sp, "tls: { domain_input: ECHO_DOMAIN }", `tls: { domain_input: ECHO_DOMAIN, alpn: ["#x"] }`}}, nil, `l4.routes[2].tls.alpn[0]: "#x" is not an ALPN protocol`},
		{"l4 tls alpn empty", []edit{{sp, "tls: { domain_input: ECHO_DOMAIN }", `tls: { domain_input: ECHO_DOMAIN, alpn: [""] }`}}, nil, `l4.routes[2].tls.alpn[0]: "" is not an ALPN protocol`},
		{"l4 tls alpn mark", []edit{{sp, "tls: { domain_input: ECHO_DOMAIN }", "tls: { domain_input: ECHO_DOMAIN, alpn: [stowage-no-alpn] }"}}, nil, `l4.routes[2].tls.alpn[0]: "stowage-no-alpn" is Stowage's own`},
		{"l4 tls alpn twice", []edit{{sp, "tls: { domain_input: ECHO_DOMAIN }", "tls: { domain_input: ECHO_DOMAIN, alpn: [echo, echo] }"}}, nil, `l4.routes[2].tls.alpn[1]: "echo" is listed twice`},
		{"absolute path", []edit{{sp, "compose: deploy/compose.yaml", "compose: /etc/compose.yaml"}}, nil, "must be relative to the project root"},
		{"audit unsigned", []edit{{sp, "provider: cosign-key\n    keys: [env://ATLAS_SIGNING_KEY]", "provider: none\n    keys: [env://ATLAS_SIGNING_KEY]"}}, nil, "audit: a project that signs no release"},
		{"audit fail_on", []edit{{sp, "fail_on: critical", "fail_on: none"}}, nil, `audit.fail_on: "none": one of negligible`},
		{"audit allow missing", []edit{{sp, "allow: audit-allow.yaml", "allow: no-such.yaml"}}, nil, "audit.allow: no-such.yaml:"},
		{"audit allow reason", []edit{{"audit-allow.yaml", "  reason: a fixture", "  reasons: a fixture"}}, nil, "audit.allow: audit-allow.yaml: yaml: unmarshal errors"},
		{"audit allow date", []edit{{"audit-allow.yaml", "expires: 2027-01-31", "expires: 2027-02-30"}}, nil, `expires "2027-02-30": a date`},
		// Stowage's images are the release's only when its graph builds them: no volume owned, no chown.
		{"audit allow stowage image not built", []edit{{sp, "postgres: { uid: 70 }", "postgres: {}"}, {sp, "spool:    { uid: 65532 }", "spool:    {}"}, {"audit-allow.yaml", "artifact: os", "artifact: chown"}}, nil, `artifact "chown" is no artifact of the release: one of api, ingest, postgres, provision, ui, os, front, backup, audit, installer, or "*"`},
		{"audit allow backup runner not built", []edit{{sp, "backup:\n  provider: pg-age-rclone\n", "backup:\n  provider: command\n  command: [./backup.sh]\n"}, {sp, "  default_profile: full\n  profiles:\n    full: all\n    config: [organisations, users, api_keys, settings]\n    lean: { exclude: [events, \"audit_*\"] }\n  volumes: [spool]", ""}, {"audit-allow.yaml", "artifact: os", "artifact: backup"}}, nil, `artifact "backup" is no artifact of the release`},
		{"audit allow scanner not built", []edit{{sp, "signing:\n  - provider: cosign-key\n    keys: [env://ATLAS_SIGNING_KEY]\n    public_keys: [keys/release-2026.pub]\n", "signing: [{ provider: none }]\n"}, {"audit-allow.yaml", "artifact: os", "artifact: audit"}}, nil, `artifact "audit" is no artifact of the release`},
		{"audit allow artifact", []edit{{"audit-allow.yaml", "artifact: os", "artifact: osx"}}, nil, `audit.allow: audit-allow.yaml: allowance GO-0000-0001 in osx (package example.com/fixture) (path /usr/bin/fixture): artifact "osx" is no artifact of the release: one of api, ingest, postgres, provision, ui, os, front, backup, chown, audit, installer, or "*"`},
		{"audit allow path", []edit{{"audit-allow.yaml", "path: /usr/bin/fixture", "path: usr/bin/fixture"}}, nil, `path "usr/bin/fixture": an absolute, clean path`},
		{"audit allow forever", []edit{{"audit-allow.yaml", "expires: 2027-01-31", "expires: 2099-01-01"}}, nil, "expires 2099-01-01: more than a year ahead"},
		{"contexts name", []edit{{sp, "contexts: { schema: migrations }", "contexts: { Schema: migrations }"}}, nil, `images.api.contexts: "Schema" is not a build context name`},
		{"contexts name end", []edit{{sp, "contexts: { schema: migrations }", "contexts: { schema-: migrations }"}}, nil, `images.api.contexts: "schema-" is not a build context name`},
		{"contexts name twice", []edit{{sp, "contexts: { schema: migrations }", "contexts: { a..b: migrations }"}}, nil, `images.api.contexts: "a..b" is not a build context name`},
		{"contexts missing", []edit{{sp, "contexts: { schema: migrations }", "contexts: { schema: no-such }"}}, nil, "images.api.contexts.schema: no-such does not exist"},
		{"contexts scratch", []edit{{sp, "contexts: { schema: migrations }", "contexts: { schema: migrations, scratch: ui }"}}, nil, `images.api.contexts: "scratch" collides with a name BuildKit gives its own`},
		{"contexts context", []edit{{sp, "contexts: { schema: migrations }", "contexts: { schema: migrations, context: ui }"}}, nil, `images.api.contexts: "context" collides with a name BuildKit gives its own`},
		{"contexts file", []edit{{sp, "contexts: { schema: migrations }", "contexts: { schema: docker/api.Dockerfile }"}}, nil, "images.api.contexts.schema: docker/api.Dockerfile is not a directory"},
		{"untracked outside", []edit{{sp, "untracked: [{ path: server/vendor/codec.bin }]", "untracked: [{ path: ../codec.bin }]"}}, nil, `images.api.untracked[0].path: "../codec.bin" leaves the project root`},
		{"untracked twice", []edit{{sp, "untracked: [{ path: server/vendor/codec.bin }]", "untracked: [{ path: server/vendor/codec.bin }, { path: ./server/vendor/codec.bin, required: true }]"}}, nil, "images.api.untracked[1].path: server/vendor/codec.bin is named twice"},
		{"untracked directory", []edit{{sp, "untracked: [{ path: server/vendor/codec.bin }]", "untracked: [{ path: server }]"}}, nil, "images.api.untracked[0].path: server is not a file"},
		{"untracked not sent", []edit{{sp, "ui:        { context: ui, dockerfile: ui/Dockerfile }", "ui:        { context: ui, dockerfile: ui/Dockerfile, untracked: [{ path: server/vendor/codec.bin }] }"}}, nil, "images.ui.untracked[0].path: server/vendor/codec.bin is in neither the build's context (ui) nor a named one: the build is not sent it"},
		{"untracked ignored", nil, map[string]string{"docker/api.Dockerfile.dockerignore": "server/vendor/\n"}, "images.api.untracked[0].path: server/vendor/codec.bin is kept out of the build by its context's .dockerignore"},
		{"untracked key", []edit{{sp, "untracked: [{ path: server/vendor/codec.bin }]", "untracked: [{ file: server/vendor/codec.bin }]"}}, nil, "field file not found"},
		{"contexts git", []edit{{sp, "contexts: { schema: migrations }", "contexts: { schema: migrations, vendored: vendored }"}}, map[string]string{"vendored/.git": "gitdir: ../.git/modules/vendored\n", "vendored/a": "a\n"}, "images.api.contexts.vendored: vendored/.git: the build context holds .git"},
		{"contexts ref", []edit{{sp, "ingest:    { context: ., dockerfile: docker/ingest.Dockerfile, inputs: [server/] }", "ingest:    { ref: \"registry.example.test/ingest@sha256:" + strings.Repeat("a", 64) + "\", contexts: { vendored: ui } }"}}, nil, "images.ingest: ref and build fields are exclusive"},
		{"add_hosts name", []edit{{sp, "packages.atlas.test: [", "Packages.atlas.test: ["}}, nil, `images.api.add_hosts: "Packages.atlas.test" is not a host name`},
		{"add_hosts address", []edit{{sp, "[192.0.2.10, 192.0.2.11]", "[192.0.2.10, 192.0.2]"}}, nil, `images.api.add_hosts.packages.atlas.test[1]: "192.0.2" is not an IP address without a zone`},
		{"add_hosts zone", []edit{{sp, "[192.0.2.10, 192.0.2.11]", "[fe80::1%eth0]"}}, nil, `"fe80::1%eth0" is not an IP address without a zone`},
		{"add_hosts empty", []edit{{sp, "[192.0.2.10, 192.0.2.11]", "[]"}}, nil, `images.api.add_hosts.packages.atlas.test: is empty`},
		{"add_hosts twice", []edit{{sp, "[192.0.2.10, 192.0.2.11]", "[192.0.2.10, 192.0.2.10]"}}, nil, `images.api.add_hosts.packages.atlas.test[1]: 192.0.2.10 is given twice`},
		{"transparent unknown role", []edit{{sp, "transparent: [vpn0]", "transparent: [vpn1]"}}, nil, `services.vpn.transparent[0]: "vpn1" is not one of host.interfaces`},
		{"transparent twice", []edit{{sp, "transparent: [vpn0]", "transparent: [vpn0, vpn0]"}}, nil, "services.vpn.transparent[1]: vpn0 is given twice"},
		{"set from a shape's input", []edit{{sp, `prompt: "Probe addresses ingest trusts, comma-separated (empty: none)", optional: true, shapes: [docker, kairos]`, `prompt: "Probe addresses ingest trusts, comma-separated (empty: none)", optional: true, shapes: [kairos]`}}, nil, "services.ingest.sets.trusted: TRUSTED_PROBES must be asked on every shape the table loads on"},
		{"set from a profile's input", []edit{{sp, `prompt: "Probe addresses ingest trusts, comma-separated (empty: none)", optional: true`, `prompt: "Probe addresses ingest trusts, comma-separated (empty: none)", optional: true, profile: relay`}}, nil, "services.ingest.sets.trusted: TRUSTED_PROBES is asked only with the profile relay"},
		{"sets empty", []edit{{sp, "sets: { trusted: TRUSTED_PROBES }", "sets: {}"}}, nil, "services.ingest.sets: is empty"},
		{"set not in the table", []edit{{sp, "sets: { trusted: TRUSTED_PROBES }", "sets: { trusty: TRUSTED_PROBES }"}}, nil, "services.ingest.sets.trusty: the table inet ingest declares no set trusty"},
		{"set from no input", []edit{{sp, "sets: { trusted: TRUSTED_PROBES }", "sets: { trusted: NO_SUCH }"}}, nil, "services.ingest.sets.trusted: NO_SUCH is not an input"},
		{"set from a secret", []edit{{sp, `prompt: "Probe addresses ingest trusts, comma-separated (empty: none)", optional: true`, `prompt: "Probe addresses ingest trusts, comma-separated (empty: none)", optional: true, secret: true`}}, nil, "services.ingest.sets.trusted: TRUSTED_PROBES is secret"},
		{"set from a mode's input", []edit{{sp, `prompt: "Probe addresses ingest trusts, comma-separated (empty: none)", optional: true`, `prompt: "Probe addresses ingest trusts, comma-separated (empty: none)", optional: true, when: tls`}}, nil, "services.ingest.sets.trusted: TRUSTED_PROBES is asked only when tls"},
		{"set default", []edit{{sp, `prompt: "Probe addresses ingest trusts, comma-separated (empty: none)", optional: true`, `prompt: "Probe addresses ingest trusts, comma-separated (empty: none)", optional: true, default: "192.0.2.1; drop"`}}, nil, `services.ingest.sets.trusted: TRUSTED_PROBES's default: element "192.0.2.1; drop"`},
		{"sets without a table", []edit{{sp, "api: { memory: { percent: 10, min: 256M }, cpus", "api: { memory: { percent: 10, min: 256M }, sets: { probes: TRUSTED_PROBES }, cpus"}}, nil, "services.api.sets: fills the sets of api's own table: give it nftables"},
		{"feeds empty", []edit{{sp, "feeds: [ingest]", "feeds: []"}}, nil, "services.api.feeds: is empty"},
		{"feeds twice", []edit{{sp, "feeds: [ingest]", "feeds: [ingest, ingest]"}}, nil, "services.api.feeds[1]: ingest is given twice"},
		{"feeds no table", []edit{{sp, "feeds: [ingest]", "feeds: [echo]"}}, nil, "services.api.feeds[0]: echo has no nftables table (services.echo.nftables)"},
		{"flush_conntrack without a table", []edit{{sp, "api: { memory: { percent: 10, min: 256M }, cpus", "api: { memory: { percent: 10, min: 256M }, flush_conntrack: true, cpus"}}, nil, "services.api.flush_conntrack: api has no nftables table (services.api.nftables)"},
		{"feeds itself", []edit{{sp, "sets: { trusted: TRUSTED_PROBES }, flush", "sets: { trusted: TRUSTED_PROBES }, feeds: [ingest], flush"}}, nil, "services.ingest.feeds[0]: is ingest itself"},
		{"transparent empty", []edit{{sp, "transparent: [vpn0]", "transparent: []"}}, nil, "services.vpn.transparent: is empty"},
		{"transparent without a table", []edit{{sp, "nftables: deploy/vpn.nft, transparent", "transparent"}}, nil, "services.vpn.transparent: vpn's own table steers the traffic to its sockets: give it nftables"},
		{"transparent off the host's network", []edit{{sp, "host_network: true, nftables: deploy/vpn.nft", "nftables: deploy/vpn.nft"}}, nil, "services.vpn.transparent: a transparent socket is on the host's network"},
		{"host network with network_mode", []edit{{cp, "    command: [atlas-server, echo, \"17008\"]\n", "    command: [atlas-server, echo, \"17008\"]\n    network_mode: none\n"}}, nil, "services.vpn.host_network: vpn sets network_mode none in deploy/compose.yaml"},
		{"host network with ports", []edit{{cp, "    expose: [\"17008\"]\n", "    expose: [\"17008\"]\n    ports: [\"127.0.0.1:17009:17008\"]\n"}}, nil, "deploy/compose.yaml: services.vpn.ports: vpn runs on the host's network (services.vpn.host_network), where it listens on its ports itself"},
		{"host network with networks", []edit{{cp, "    expose: [\"17008\"]\n", "    expose: [\"17008\"]\n    networks: [default]\n"}}, nil, "deploy/compose.yaml: services.vpn.networks: vpn runs on the host's network (services.vpn.host_network), which holds no other"},
		{"host network scaled", []edit{{cp, "    expose: [\"17008\"]\n", "    expose: [\"17008\"]\n    scale: 2\n"}}, nil, "deploy/compose.yaml: services.vpn: 2 containers: vpn runs on the host's network (services.vpn.host_network), where one container holds its ports"},
		{"host network with an address of its own", []edit{{sp, "relay: { interface: edge", "relay: { host_network: true, interface: edge"}}, nil, "services.relay.interface: relay runs on the host's network (host_network)"},
		{"host network route bound on Docker", []edit{{sp, "echo: { cpus: 1, irq: on }", "echo: { cpus: 1, irq: on, host_network: true }"}}, nil, "l4.routes[0].bind_input: echo runs on the host's network (services.echo.host_network)"},
		{"forward to an unknown role", []edit{{sp, "forward: [uplink]", "forward: [wan]"}}, nil, `host.interfaces.vpn0.forward[0]: "wan" is not one of host.interfaces`},
		{"forward to itself", []edit{{sp, "forward: [uplink]", "forward: [vpn0]"}}, nil, "host.interfaces.vpn0.forward[0]: is vpn0 itself"},
		{"forward twice", []edit{{sp, "forward: [uplink]", "forward: [uplink, uplink]"}}, nil, "host.interfaces.vpn0.forward[1]: uplink is given twice"},
		{"forward empty", []edit{{sp, "forward: [uplink]", "forward: []"}}, nil, "host.interfaces.vpn0.forward: is empty"},
		{"build network", []edit{{sp, "    network: default\n", "    network: bridge\n"}}, nil, `images.api.network: "bridge" is not a build network: default, host, none`},
		{"build keys with ref", []edit{{sp, "postgres:  { context: postgres, dockerfile: postgres/Dockerfile }", `postgres:  { network: none, ref: "postgres:18-alpine@sha256:5a7b763f3942d5a6fb42d1d966db8b86de69dfb6ebe7a95670231bc110622a9d" }`}}, nil, "images.postgres: ref and build fields are exclusive"},
		{"memory share of 0", []edit{{sp, memShares, "services:\n  postgres: { memory: 0 }\n"}}, nil, "services.postgres.memory: 0: a percent of the host's RAM, from 1 to 90"},
		{"memory share over 90", []edit{{sp, memShares, "services:\n  postgres: { memory: 91 }\n"}}, nil, "services.postgres.memory: 91: a percent of the host's RAM, from 1 to 90"},
		{"memory shares over 90", []edit{{sp, memShares, "services:\n  postgres: { memory: 60 }\n  api: { memory: 31 }\n"}}, nil, "services: the memory shares total 91 %: at most 90"},
		{"memory share of no service", []edit{{sp, memShares, "services:\n  postgres: { memory: 25 }\n  search: { memory: 10 }\n"}}, nil, `services.search: service "search" is not in deploy/compose.yaml`},
		{"memory share max under the least", []edit{{sp, memShares, "services:\n  api: { memory: { percent: 25, max: 67108863 } }\n"}}, nil, "services.api.memory.max: 67108863: 67108863 for api, under 64M, the least limit"},
		{"memory share max under the least per container", []edit{{sp, memShares, "services:\n  api: { memory: { percent: 10, max: 255M } }\n"}, {"deploy/compose.yaml", "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    deploy: { replicas: \"4\" }\n    image: ${STOWAGE_IMAGE_API}\n"}}, nil, "services.api.memory.max: 255M: 65280K for each of api's 4 containers, under 64M"},
		{"memory share max under a GiB reservation", []edit{{sp, memShares, "services:\n  postgres: { memory: { percent: 25, max: 1535M } }\n"}, {"deploy/compose.yaml", "    mem_limit: 256m ", "    mem_reservation: 1.5GiB\n    mem_limit: 256m "}}, nil, "services.postgres.memory.max: 1535M: 1535M for postgres, under the 1536M limit"},
		{"memory share max under the compose limit", []edit{{sp, memShares, "services:\n  postgres: { memory: { percent: 25, max: 255M } }\n"}}, nil, "services.postgres.memory.max: 255M: 255M for postgres, under the 256M limit or reservation deploy/compose.yaml gives it itself"},
		{"memory share max under the replicas' limits", []edit{{sp, memShares, "services:\n  postgres: { memory: { percent: 25, max: 511M } }\n"}, {"deploy/compose.yaml", "    mem_limit: 256m ", "    scale: 2\n    mem_limit: 256m "}}, nil, "services.postgres.memory.max: 511M: 261632K for each of postgres's 2 containers, under the 256M limit or reservation"},
		{"memory share max under the reservation", []edit{{sp, memShares, "services:\n  postgres: { memory: { percent: 25, max: 1G } }\n"}, {"deploy/compose.yaml", "    mem_limit: 256m ", "    mem_reservation: 1.5g\n    mem_limit: 256m "}}, nil, "services.postgres.memory.max: 1G: 1G for postgres, under the 1536M limit"},
		{"memory share max under the base's limit", []edit{{sp, memShares, "services:\n  api: { memory: { percent: 25, max: 1G } }\n"}, {"deploy/compose.yaml", "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    extends: postgres\n    image: ${STOWAGE_IMAGE_API}\n"}, {"deploy/compose.yaml", "    mem_limit: 256m ", "    mem_limit: 2g "}}, nil, "services.api.memory.max: 1G: 1G for api, under the 2G limit"},
		{"memory share min under the least", []edit{{sp, memShares, "services:\n  api: { memory: { percent: 25, min: 67108863 } }\n"}}, nil, "services.api.memory.min: 67108863: 67108863 for api, under 64M, the least limit"},
		{"memory share min under the least per container", []edit{{sp, memShares, "services:\n  api: { memory: { percent: 10, min: 255M } }\n"}, {"deploy/compose.yaml", "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    deploy: { replicas: \"4\" }\n    image: ${STOWAGE_IMAGE_API}\n"}}, nil, "services.api.memory.min: 255M: 65280K for each of api's 4 containers, under 64M"},
		{"memory share min over max", []edit{{sp, memShares, "services:\n  api: { memory: { percent: 10, min: 1025M, max: 1G } }\n"}}, nil, "services.api.memory.min: 1025M: over the share's max 1G"},
		{"memory share min over max by a byte", []edit{{sp, memShares, "services:\n  api: { memory: { percent: 10, min: 1073741825, max: 1G } }\n"}}, nil, "services.api.memory.min: 1073741825: over the share's max 1G"},
		{"memory share max without percent", []edit{{sp, memShares, "services:\n  postgres: { memory: { max: 16G } }\n"}}, nil, "services.postgres.memory: 0: a percent of the host's RAM"},
		{"vm size empty", []edit{{sp, vmSizeLine, "size: {}"}}, nil, "shapes.kairos.size is written with nothing under it: give min, recommended or both, or remove size"},
		{"vm size states nothing", []edit{{sp, vmSizeLine, "size: { min: {} }"}}, nil, "shapes.kairos.size.min is written with nothing under it: give cpus, memory or disk, or remove min"},
		{"vm size negative cpus", []edit{{sp, vmSizeLine, "size: { min: { cpus: -1 } }"}}, nil, "cpus: -1: at least 1"},
		{"vm size small memory", []edit{{sp, vmSizeLine, "size: { min: { memory: 1023M } }"}}, nil, "shapes.kairos.size.min.memory: 1023M: whole MiB, at least 1G"},
		{"vm size partial MiB", []edit{{sp, vmSizeLine, "size: { min: { memory: 2097153K } }"}}, nil, "shapes.kairos.size.min.memory: 2097153K: whole MiB"},
		{"vm size small disk", []edit{{sp, vmSizeLine, "size: { recommended: { disk: 3G } }"}}, nil, "shapes.kairos.size.recommended.disk: 3G: whole GiB, at least 4G"},
		{"vm size partial GiB", []edit{{sp, vmSizeLine, "size: { recommended: { disk: 16385M } }"}}, nil, "shapes.kairos.size.recommended.disk: 16385M: whole GiB"},
		{"vm size min over recommended cpus", []edit{{sp, vmSizeLine, "size: { min: { cpus: 4 }, recommended: { cpus: 3 } }"}}, nil, "shapes.kairos.size.recommended.cpus: 3: under the minimum 4"},
		{"vm size min over recommended memory", []edit{{sp, vmSizeLine, "size: { min: { memory: 8G }, recommended: { memory: 8191M } }"}}, nil, "shapes.kairos.size.recommended.memory: 8191M: under the minimum 8G"},
		{"vm size min over recommended disk", []edit{{sp, vmSizeLine, "size: { min: { disk: 41G }, recommended: { disk: 40G } }"}}, nil, "shapes.kairos.size.recommended.disk: 40G: under the minimum 41G"},
		{"vm size min left empty", []edit{{sp, vmSizeLine, "size: { min: , recommended: { cpus: 2 } }"}}, nil, "shapes.kairos.size.min is written with nothing under it"},
		{"vm size left empty", []edit{{sp, vmSizeLine, "size:"}}, nil, "shapes.kairos.size is written with nothing under it"},
		{"memory shares empty", []edit{{sp, servicesBlock, "services: {}\n"}}, nil, "services is written with nothing under it: name a service, or remove services"},
		{"services left empty", []edit{{sp, servicesBlock, "services:\n"}}, nil, "services is written with nothing under it"},
		{"service asking nothing", []edit{{sp, memShares, "services:\n  api: {}\n"}}, nil, "services.api: says nothing"},
		{"tune profile unknown", []edit{{sp, "  profile: network   #", "  profile: shared   #"}}, nil, `tune.profile: "shared": default or network`},
		{"tune profile missing", []edit{{sp, "  profile: network   #", "  other: network   #"}}, nil, "field other not found"},
		{"tune profile empty", []edit{{sp, "  profile: network   #", "  profile: \"\"   #"}}, nil, "tune.profile: missing"},
		{"tune left empty", []edit{{sp, "tune:\n  profile: network   # a heavy network load: the hosts are tuned for it (default: Docker's path alone)\n", "tune:\n"}}, nil, "tune is written with nothing under it: give its profile, or remove tune"},
		{"login user", []edit{{sp, "basic_auth: { user: ops, secret: OPS_PASSWORD }", "basic_auth: { user: \"o:ps\", secret: OPS_PASSWORD }"}}, nil, `front.routes[3].basic_auth.user: "o:ps" must be 1 to 64 letters`},
		{"login user missing", []edit{{sp, "basic_auth: { user: ops, secret: OPS_PASSWORD }", "basic_auth: { secret: OPS_PASSWORD }"}}, nil, `front.routes[3].basic_auth.user: "" must be`},
		{"login secret missing", []edit{{sp, "basic_auth: { user: ops, secret: OPS_PASSWORD }", "basic_auth: { user: ops }"}}, nil, "front.routes[3].basic_auth.secret: is required"},
		{"login secret unknown", []edit{{sp, "basic_auth: { user: ops, secret: OPS_PASSWORD }", "basic_auth: { user: ops, secret: NOPE }"}}, nil, "front.routes[3].basic_auth.secret: NOPE is neither a secret nor an input"},
		{"login secret not secret", []edit{{sp, "basic_auth: { user: ops, secret: OPS_PASSWORD }", "basic_auth: { user: ops, secret: ECHO_ADDRESS }"}}, nil, "front.routes[3].basic_auth.secret: ECHO_ADDRESS is not secret"},
		{"settable database password", []edit{{sp, "{ key: POSTGRES_PASSWORD,       gen: pass18 }", "{ key: POSTGRES_PASSWORD,       gen: pass18, settable: true }"}}, nil, "secrets[3].settable: POSTGRES_PASSWORD is read by the database's service postgres, which keeps the value it was first made with"},
		{"settable password the database's base reads", []edit{{sp, "{ key: POSTGRES_PASSWORD,       gen: pass18 }", "{ key: POSTGRES_PASSWORD,       gen: pass18, settable: true }"},
			{cp, "  postgres:\n    image: ${STOWAGE_IMAGE_POSTGRES}\n", "  pgenv:\n    image: ${STOWAGE_IMAGE_POSTGRES}\n    environment: [POSTGRES_PASSWORD]\n  postgres:\n    extends: pgenv\n    image: ${STOWAGE_IMAGE_POSTGRES}\n"},
			{cp, "      POSTGRES_PASSWORD: ${POSTGRES_PASSWORD}\n", ""}}, nil, "secrets[3].settable: POSTGRES_PASSWORD is read by the database's service postgres"},
		{"settable password file the database mounts", []edit{{sp, "{ key: POSTGRES_PASSWORD,       gen: pass18 }", "{ key: POSTGRES_PASSWORD,       gen: pass18, as_file: true, settable: true }"},
			{cp, "      POSTGRES_PASSWORD: ${POSTGRES_PASSWORD}\n    volumes:\n", "      POSTGRES_PASSWORD_FILE: /run/secrets/pw\n    volumes:\n      - ${STOWAGE_SECRET_FILE_POSTGRES_PASSWORD}:/run/secrets/pw:ro\n"}},
			nil, "secrets[3].settable: POSTGRES_PASSWORD is read by the database's service postgres"},
		{"replaced secret rotated", []edit{{sp, "gen: hex32, rotation: true }", "gen: hex32, rotation: true, replace: true }"}}, nil, "secrets[2].replace: INTERNAL_SERVICE_SECRET rotates: `secrets rotate` changes it in three passes; keep one of rotation and replace"},
		{"replaced secret settable", []edit{{sp, "gen: pass18, settable: true }", "gen: pass18, settable: true, replace: true }"}}, nil, "secrets[5].replace: OPS_PASSWORD is settable"},
		{"replaced database password", []edit{{sp, "{ key: POSTGRES_PASSWORD,       gen: pass18 }", "{ key: POSTGRES_PASSWORD,       gen: pass18, replace: true }"}}, nil, "secrets[3].replace: POSTGRES_PASSWORD is read by the database's service postgres, which keeps the value it was first made with: a secret the data is made with is never replaced"},
		{"replaced database password beside a compose error", []edit{{sp, "{ key: POSTGRES_PASSWORD,       gen: pass18 }", "{ key: POSTGRES_PASSWORD,       gen: pass18, replace: true }"},
			{cp, "  postgres:\n    image: ${STOWAGE_IMAGE_POSTGRES}\n", "  other:\n    extends: { file: base.yaml, service: x }\n  postgres:\n    image: ${STOWAGE_IMAGE_POSTGRES}\n"}}, nil, "secrets[3].replace: POSTGRES_PASSWORD is read by the database's service postgres"},
		{"rotated database password", []edit{{sp, "{ key: POSTGRES_PASSWORD,       gen: pass18 }", "{ key: POSTGRES_PASSWORD,       gen: pass18, rotation: true }"}}, nil, "secrets[3].rotation: POSTGRES_PASSWORD is read by the database's service postgres, which keeps the value it was first made with: a secret the data is made with is never rotated"},
		{"replaced secret the database's env_file gives", []edit{{cp, "    environment:\n      POSTGRES_DB: atlas\n", "    env_file: [.env]\n    environment:\n      POSTGRES_DB: atlas\n"}}, nil, "secrets[1].replace: SESSION_SECRET is read by the database's service postgres"},
		{"settable secret rotated", []edit{{sp, "gen: hex32, rotation: true }", "gen: hex32, rotation: true, settable: true }"}}, nil, "secrets[2].settable: INTERNAL_SERVICE_SECRET rotates: `secrets rotate` changes it"},
		{"login secret rotated", []edit{{sp, "basic_auth: { user: ops, secret: OPS_PASSWORD }", "basic_auth: { user: ops, secret: INTERNAL_SERVICE_SECRET }"}}, nil, "front.routes[3].basic_auth.secret: INTERNAL_SERVICE_SECRET rotates"},
		{"login beside forward auth", []edit{{sp, "uri_input: AUTH_URI, copy_headers: [X-Auth-Request-User] }\n", "uri_input: AUTH_URI, copy_headers: [X-Auth-Request-User] }\n      basic_auth: { user: ops, secret: OPS_PASSWORD }\n"}}, nil, "front.routes[1].basic_auth: and forward_auth both ask who the client is"},
		{"login field unknown", []edit{{sp, "basic_auth: { user: ops, secret: OPS_PASSWORD }", "basic_auth: { user: ops, secret: OPS_PASSWORD, realm: x }"}}, nil, "field realm not found"},
		{"l4 port mapped on the vm", []edit{{sp, "port: 17007, upstream: echo:17007, address_input", "port: 17008, upstream: echo:17007, address_input"}}, nil, "l4.routes[0].upstream: echo:17007: on the VM the service runs on the host's network, where nothing maps one port to another: it listens on the route's port, 17008"},
		{"l4 service on a network", []edit{{cp, "  echo:\n    image: ${STOWAGE_IMAGE_INGEST}\n", "  echo:\n    networks: [default]\n    image: ${STOWAGE_IMAGE_INGEST}\n"}}, nil, "deploy/compose.yaml: services.echo.networks: the VM runs echo on the host's network (the L4 route echo), which holds no other"},
		{"l4 service scaled", []edit{{cp, "  echo:\n    image: ${STOWAGE_IMAGE_INGEST}\n", "  echo:\n    scale: 2\n    image: ${STOWAGE_IMAGE_INGEST}\n"}}, nil, "deploy/compose.yaml: services.echo: 2 containers: the VM runs echo on the host's network (the L4 route echo), where one container holds its ports"},
		{"file input type named", []edit{{sp, "type: pem, optional: true", "type: text, optional: true"}}, nil, `"text": expected file or pem`},
		{"file input default", []edit{{sp, "type: pem, optional: true", "type: pem, default: x, optional: true"}}, nil, "a file input is given as a file: no default"},
		{"file input advanced and required", []edit{{sp, "type: pem, optional: true", "type: pem, advanced: true, required: true"}}, nil, "an advanced input is never asked and takes the compose file's default: no required, no default"},
		{"finish check without rotation", []edit{{sp, "gen: hex32, rotation: true }", "gen: hex32, replace: true }"}}, nil, "secrets[2].finish_check: INTERNAL_SERVICE_SECRET does not rotate"},
		{"finish check image", []edit{{sp, "finish_check: { image: provision,", "finish_check: { image: nope,"}}, nil, `secrets[2].finish_check.image: "nope" is not an images key`},
		{"finish check cmd", []edit{{sp, "cmd: [rotation.py]", "cmd: []"}}, nil, "secrets[2].finish_check.cmd: is required"},
		{"finish check env", []edit{{sp, "cmd: [rotation.py], env: [INTERNAL_SERVICE_SECRET]", "cmd: [rotation.py], env: [INTERNAL_SERVICE_SECRET_PREVIOUS]"}}, nil, "secrets[2].finish_check.env[0]: INTERNAL_SERVICE_SECRET_PREVIOUS is no input, secret or safe default"},
		{"file input as text", []edit{{cp, "ORG_NAME: ${ORG_NAME}", "ORG_NAME: ${API_CA_BUNDLE}"}}, nil, "${API_CA_BUNDLE} is a file input: what is recorded for it is no text to read; mount ${STOWAGE_INPUT_FILE_API_CA_BUNDLE}"},
		{"file path of no file input", []edit{{cp, "${STOWAGE_INPUT_FILE_API_CA_BUNDLE}", "${STOWAGE_INPUT_FILE_ORG_NAME}"}}, nil, "STOWAGE_INPUT_FILE_ORG_NAME names no file input"},
		{"file path of no input", []edit{{cp, "${STOWAGE_INPUT_FILE_API_CA_BUNDLE}", "${STOWAGE_INPUT_FILE_NOPE}"}}, nil, "STOWAGE_INPUT_FILE_NOPE names no file input"},
		{"file input as a domain", []edit{{sp, "domain_input: CONSOLE_DOMAIN\n      upstream: ui:8080", "domain_input: API_CA_BUNDLE\n      upstream: ui:8080"}}, nil, "front.routes[0].domain_input: API_CA_BUNDLE is a file input"},
		{"file input as an allowlist", []edit{{sp, "allow_input: INGEST_SOURCES ", "allow_input: API_CA_BUNDLE "}}, nil, ".allow_input: API_CA_BUNDLE is a file input"},
		{"file input as an L4 bind", []edit{{sp, "bind_input: ECHO_BIND", "bind_input: API_CA_BUNDLE"}}, nil, "l4.routes[0].bind_input: API_CA_BUNDLE is a file input"},
		{"file input in a default", []edit{{sp, "default: localhost, shapes", "default: \"${API_CA_BUNDLE}\", shapes"}}, nil, ".default: API_CA_BUNDLE is a file input"},
		{"file input as forward auth's address", []edit{{sp, "forward_auth: { address_input: AUTH_ADDRESS", "forward_auth: { address_input: API_CA_BUNDLE"}}, nil, ".forward_auth.address_input: API_CA_BUNDLE is a file input"},
		{"file input as forward auth's uri", []edit{{sp, "uri_input: AUTH_URI", "uri_input: API_CA_BUNDLE"}}, nil, ".forward_auth.uri_input: API_CA_BUNDLE is a file input"},
		{"file input as a login's secret", []edit{{sp, "secret: OPS_PASSWORD", "secret: API_CA_BUNDLE"}}, nil, ".basic_auth.secret: API_CA_BUNDLE is a file input"},
		{"file input as an L4 address", []edit{{sp, "address_input: ECHO_ADDRESS", "address_input: API_CA_BUNDLE"}}, nil, "l4.routes[0].address_input: API_CA_BUNDLE is a file input"},
		{"file input as an L4 allowlist", []edit{{sp, "allow_input: ECHO_SOURCES", "allow_input: API_CA_BUNDLE"}}, nil, "l4.routes[1].allow_input: API_CA_BUNDLE is a file input"},
		{"file input as a service's address", []edit{{sp, "address_input: RELAY_ADDRESS", "address_input: API_CA_BUNDLE"}}, nil, "services.relay.address_input: API_CA_BUNDLE is a file input"},
		{"file input as a table's", []edit{{sp, "nftables: { input: INGEST_POSTURE", "nftables: { input: API_CA_BUNDLE"}}, nil, "services.ingest.nftables.input: API_CA_BUNDLE is a file input"},
		{"file input as an extension's key", []edit{{sp, "key_input: SEARCH_KEY", "key_input: API_CA_BUNDLE"}}, nil, "extensions[0].key_input: API_CA_BUNDLE is a file input"},
		{"file input as a set's", []edit{{sp, "vpn: { host_network: true,", "vpn: { sets: { blocked: API_CA_BUNDLE }, host_network: true,"}}, nil, "services.vpn.sets: API_CA_BUNDLE is a file input"},
		{"file input as an extension's", []edit{{sp, "input: SEARCH_URL, key_input", "input: API_CA_BUNDLE, key_input"}}, nil, "extensions[0].input: API_CA_BUNDLE is a file input"},
		{"hook network undeclared", []edit{{sp, "    cmd: [provision.py]\n", "    cmd: [provision.py]\n    network: backend\n"}, {cp, "\nvolumes:\n", "\nnetworks:\n  data: {}\n  edge: {}\n\nvolumes:\n"}}, nil, "hooks.provision.network: deploy/compose.yaml declares no network backend (its networks: default, data, edge)"},
		{"hook network, none declared", []edit{{sp, "    cmd: [provision.py]\n", "    cmd: [provision.py]\n    network: backend\n"}}, nil, "declares no network backend (its networks: default)"},
		{"hook network's name", []edit{{sp, "    cmd: [provision.py]\n", "    cmd: [provision.py]\n    network: \"a b\"\n"}}, nil, `hooks.provision: container: network "a b" is not a compose network's name`},
		{"hook networks", []edit{{sp, "    cmd: [provision.py]\n", "    cmd: [provision.py]\n    networks: [default]\n"}}, nil, "field networks not found"},
		{"alias the front's L4 domain", []edit{{cp, "  echo:\n", "  echo:\n    networks: { default: { aliases: [other, \"${ECHO_DOMAIN}\"] } }\n"}}, nil, "services.echo.networks.default.aliases: ${ECHO_DOMAIN} is the front's name on that network (l4.routes[2].tls.domain_input ECHO_DOMAIN)"},
		{"alias the front's domain by its bare name", []edit{{cp, "  echo:\n", "  echo:\n    networks: { default: { aliases: [\"$API_DOMAIN\"] } }\n"}}, nil, "services.echo.networks.default.aliases: $API_DOMAIN is the front's name on that network"},
		{"alias the front's domain as a default", []edit{{cp, "  echo:\n", "  echo:\n    networks: { default: { aliases: [\"${API_ALIAS:-${API_DOMAIN}}\"] } }\n"}}, nil, "services.echo.networks.default.aliases: ${API_ALIAS:-${API_DOMAIN}} is the front's name on that network"},
		{"alias the front's route domain", []edit{{cp, "  echo:\n", "  echo:\n    networks: { default: { aliases: [\"${API_DOMAIN:-x}\"] } }\n"}}, nil, "services.echo.networks.default.aliases: ${API_DOMAIN:-x} is the front's name on that network (front.routes["},
		{"hook env not recorded", []edit{{sp, "env: [ADMIN_EMAIL, ADMIN_PASSWORD, INTERNAL_SERVICE_SECRET, API_CA_BUNDLE]", "env: [ADMIN_EMAIL, API_URL]"}}, nil, "hooks.provision.env[1]: API_URL is no input, secret or safe default"},
		{"hook returns an input", []edit{{sp, "returns: [ADMIN_API_KEY, ADMIN_LOGIN]", "returns: [ADMIN_API_KEY, ADMIN_EMAIL]"}}, nil, "hooks.provision.returns[1]: ADMIN_EMAIL is an input, a value the install records"},
		{"hook returns a secret", []edit{{sp, "returns: [ADMIN_API_KEY, ADMIN_LOGIN]", "returns: [INTERNAL_SERVICE_SECRET]"}}, nil, "hooks.provision.returns[0]: INTERNAL_SERVICE_SECRET is a secret"},
		{"hook returns a safe default", []edit{{sp, "returns: [ADMIN_API_KEY, ADMIN_LOGIN]", "returns: [COOKIE_SECURE]"}}, nil, "hooks.provision.returns[0]: COOKIE_SECURE is a safe default"},
		{"hook returns a route domain", []edit{{sp, "returns: [ADMIN_API_KEY, ADMIN_LOGIN]", "returns: [API_DOMAIN]"}, {provisionEnv, "  API_URL:", "  API_DOMAIN: x\n  API_URL:"}}, nil,
			"hooks.provision.returns[0]: API_DOMAIN is a route domain on docker, a key of the chart's ConfigMap <release>-stowage-provision on kubernetes, a route domain on kairos"},
		{"hook returns twice", []edit{{sp, "returns: [ADMIN_API_KEY, ADMIN_LOGIN]", "returns: [ADMIN_LOGIN, ADMIN_LOGIN]"}}, nil, "hooks.provision: container: returns: ADMIN_LOGIN is listed twice"},
		{"hook returns a bad name", []edit{{sp, "returns: [ADMIN_API_KEY, ADMIN_LOGIN]", "returns: [admin-key]"}}, nil, "hooks.provision: container: returns: \"admin-key\" is not a variable name"},
		{"hook returns a provided value", []edit{{sp, "returns: [ADMIN_API_KEY, ADMIN_LOGIN]", "returns: [STOWAGE_TLS_MODE]"}}, nil, "hooks.provision: container: returns: STOWAGE_TLS_MODE is a value the install records"},
		{"hook env missing", []edit{{sp, "    env: [ADMIN_EMAIL, ADMIN_PASSWORD, INTERNAL_SERVICE_SECRET, API_CA_BUNDLE]   # all it receives, with what it returned before\n", ""}}, nil, "hooks.provision: container: env is required"},
		{"version file outside", []edit{{sp, "source: { provider: changelog, file: CHANGELOG.md }", "source: { provider: changelog, file: ../../CHANGELOG.md }"}}, nil, "version.source file: \"../../CHANGELOG.md\" leaves the project root"},
		{"changelog file absolute", []edit{{sp, "changelog: { provider: keepachangelog, file: CHANGELOG.md }", "changelog: { provider: keepachangelog, file: /etc/motd }"}}, nil, "changelog file: \"/etc/motd\" must be relative"},
		{"escaping path", []edit{{sp, "compose: deploy/compose.yaml", "compose: ../compose.yaml"}}, nil, "leaves the project root"},
		{"context is a file", []edit{{sp, "context: ui, dockerfile", "context: ui/index.html, dockerfile"}}, nil, "is not a directory"},
		{"dockerfile is a dir", []edit{{sp, "dockerfile: ui/Dockerfile", "dockerfile: ui"}}, nil, "is not a file"},
		{"unknown scheme", []edit{{sp, "scheme: { provider: calver,", "scheme: { provider: pep440,"}}, nil, "unknown provider \"pep440\""},
		{"unknown source", []edit{{sp, "source: { provider: changelog,", "source: { provider: svn,"}}, nil, "unknown provider \"svn\""},
		{"unknown changelog", []edit{{sp, "changelog: { provider: keepachangelog,", "changelog: { provider: news,"}}, nil, "unknown provider \"news\""},
		{"version source fails", []edit{{sp, "source: { provider: changelog, file: CHANGELOG.md }", "source: { provider: changelog, file: NOPE.md }"}}, nil, "NOPE.md"},
		{"no channel", []edit{{sp, "channels:\n  stable: { tag: \"v{v}\", mutable: false, latest: true }       # moves installer :latest\n  dev:    { tag: \"v{v}-dev\", mutable: true }\n", "channels: {}\n"}}, nil, "at least one channel"},
		{"bad channel name", []edit{{sp, "  dev:    {", "  Dev:    {"}}, nil, "channel name"},
		{"no prefix", []edit{{sp, "  prefix: registry.example.com/atlas\n", ""}}, nil, "single deployment point"},
		{"pull token_env", []edit{{sp, "token_env: STOWAGE_PULL_TOKEN", "token_env: pull-token"}}, nil, "registry.pull: token: token_env"},
		{"push provider missing", []edit{{sp, "push: { provider: token, user: publisher, token_env: STOWAGE_PUSH_TOKEN }", "push: { user: publisher }"}}, nil, "registry.push: provider is required"},
		{"delete provider unknown", []edit{{sp, "push: { provider: token, user: publisher, token_env: STOWAGE_PUSH_TOKEN }", "push: { provider: token, user: publisher, token_env: STOWAGE_PUSH_TOKEN }\n  delete: { provider: s3 }"}}, nil, `registry.delete: unknown provider "s3" (oci, github)`},
		{"github delete api not https", []edit{{sp, "push: { provider: token, user: publisher, token_env: STOWAGE_PUSH_TOKEN }", "push: { provider: token, user: publisher, token_env: STOWAGE_PUSH_TOKEN }\n  delete: { provider: github, api: \"http://api.github.com\" }"}}, nil, `registry.delete: github: api "http://api.github.com" is not an https URL`},
		{"github delete token not a name", []edit{{sp, "push: { provider: token, user: publisher, token_env: STOWAGE_PUSH_TOKEN }", "push: { provider: token, user: publisher, token_env: STOWAGE_PUSH_TOKEN }\n  delete: { provider: github, token_env: \"a-b\" }"}}, nil, `registry.delete: github: token_env "a-b" is not an environment variable name`},
		{"k8s schema url_env", []edit{{sp, "schema: { url_env: DATABASE_URL, image: postgres }", "schema: { url_env: \"x y\", image: postgres }"}}, nil, `shapes.kubernetes.schema.url_env: "x y" is not an environment variable name`},
		{"k8s schema without reads_newer_image", []edit{{sp, "    reads_newer_label: com.example.atlas.reads-newer-schema   # \"true\" on an image that reads a newer schema\n    reads_newer_image: api                                    # the image that carries it\n", ""}}, nil, "shapes.kubernetes.schema: needs database.schema_compat.reads_newer_image"},
		{"k8s schema image", []edit{{sp, "schema: { url_env: DATABASE_URL, image: postgres }", "schema: { url_env: DATABASE_URL, image: psql }"}}, nil, `shapes.kubernetes.schema.image: "psql" is not an images key`},
		{"signing without public keys", []edit{{sp, "    public_keys: [keys/release-2026.pub]\n", ""}}, nil, "public_keys is required"},
		{"loopback env not a safe default", []edit{{sp, `loopback_env: { COOKIE_SECURE: "false",`, `loopback_env: { DEBUG: "1", COOKIE_SECURE: "false",`}}, nil, "front.loopback_env.DEBUG: is not a safe_defaults key"},
		{"route without loopback port", []edit{{sp, "loopback_ports: { console: 3000, api: 9090, ingest: 8080, ops: 9091, status: 9092, account: 9093 }", "loopback_ports: { console: 3000, api: 9090, ops: 9091 }"}}, nil, "route ingest has no port"},
		{"loopback ports without none", []edit{{sp, "tls_modes: [acme, dns-cloudflare, byo, internal, none]", "tls_modes: [acme, dns-cloudflare, byo, internal]"}}, nil, "front.loopback_ports: tls_modes does not offer none"},
		{"loopback env without none", []edit{{sp, "tls_modes: [acme, dns-cloudflare, byo, internal, none]", "tls_modes: [acme, dns-cloudflare, byo, internal]"}}, nil, "front.loopback_env: tls_modes does not offer none"},
		{"duplicate loopback port", []edit{{sp, "account: 9093 }", "account: 9090 }"}}, nil, "front.loopback_ports.api: 9090 is already account's port"},
		{"reserved service name", nil, map[string]string{cp: "services:\n  stowage-front:\n    image: ${STOWAGE_IMAGE_API}\n"}, "names starting stowage- are Stowage's own"},
		{"reserved volume name", nil, map[string]string{cp: "services:\n  api:\n    image: ${STOWAGE_IMAGE_API}\nvolumes:\n  stowage-front-data: {}\n"}, "volumes.stowage-front-data: names starting stowage- are Stowage's own"},
		{"compose variable claimed", []edit{{sp, "  COOKIE_SECURE: \"true\"\n", "  COOKIE_SECURE: \"true\"\n  COMPOSE_PROFILES: \"x\"\n"}}, nil, "COMPOSE_PROFILES: the COMPOSE_ prefix is reserved"},
		{"process variable claimed", []edit{{sp, "  COOKIE_SECURE: \"true\"\n", "  COOKIE_SECURE: \"true\"\n  HOME: \"/\"\n"}}, nil, "HOME: the Docker client reads it"},
		{"unrecordable loopback value", []edit{{sp, `loopback_env: { COOKIE_SECURE: "false"`, `loopback_env: { COOKIE_SECURE: "it's false"`}}, nil, "front.loopback_env.COOKIE_SECURE: a value cannot hold a single quote"},
		{"routes sharing a variable", []edit{{sp, "- name: api", "- name: in_gest"}, {sp, "- name: ingest", "- name: in-gest"}, {sp, "loopback_ports: { console: 3000, api: 9090, ingest: 8080, ops: 9091, status: 9092, account: 9093 }", "loopback_ports: { console: 3000, in_gest: 9090, in-gest: 8080, ops: 9091 }"}}, nil, `"in_gest" and "in-gest" both give STOWAGE_URL_IN_GEST`},
		{"url of no route", []edit{{cp, "${STOWAGE_URL_INGEST}", "${STOWAGE_URL_INGRESS}"}}, nil, "STOWAGE_URL_INGRESS names no front route"},
		{"public key missing", []edit{{sp, "public_keys: [keys/release-2026.pub]", "public_keys: [keys/nope.pub]"}}, nil, "signing.public_keys[0]: keys/nope.pub"},
		{"public key not PEM", nil, map[string]string{"keys/release-2026.pub": "ssh-ed25519 AAAA\n"}, "is not a PEM public key"},
		{"public key unreadable DER", nil, map[string]string{"keys/release-2026.pub": "-----BEGIN PUBLIC KEY-----\nAAAA\n-----END PUBLIC KEY-----\n"}, "signing.public_keys[0]: keys/release-2026.pub: "},
		{"image key with underscore", []edit{{sp, "  ui:        {", "  u_i:       {"}}, nil, "separated by single '-'"},
		{"ref and build", []edit{{sp, "dockerfile: postgres/Dockerfile }", `dockerfile: postgres/Dockerfile, ref: "postgres:18-alpine@sha256:5a7b763f3942d5a6fb42d1d966db8b86de69dfb6ebe7a95670231bc110622a9d" }`}}, nil, "exclusive"},
		{"unpinned FROM", []edit{{"provision/Dockerfile", "FROM python:3.13-alpine@sha256:8451adc2cf05f2fb0c76ef80e3a9f9b6866b1d20137f6d39e9dc955c41cb7f56", "FROM python:3.13-alpine"}}, nil, "FROM python:3.13-alpine must be pinned"},
		{"invalid Dockerfile", []edit{{"provision/Dockerfile", "FROM python:3.13-alpine@sha256:8451adc2cf05f2fb0c76ef80e3a9f9b6866b1d20137f6d39e9dc955c41cb7f56", "FROM python:3.13-alpine@sha256:8451adc2cf05f2fb0c76ef80e3a9f9b6866b1d20137f6d39e9dc955c41cb7f56 AS a b"}}, nil, "provision/Dockerfile: dockerfile:"},
		{"unknown target", []edit{{sp, "target: runtime", "target: final"}}, nil, `"final" is not a stage`},
		{"compose no service", nil, map[string]string{cp: "services: {}\n"}, "declares no service"},
		{"compose unparsable", nil, map[string]string{cp: "services: [\n"}, "stack.compose"},
		{"unterminated interpolation", []edit{{cp, "${LOG_LEVEL:-info}", "${LOG_LEVEL:-info"}}, nil, "unterminated"},
		{"no tls mode", []edit{{sp, "tls_modes: [acme, dns-cloudflare, byo, internal, none]", "tls_modes: []"}}, nil, "at least one TLS mode"},
		{"bad route name", []edit{{sp, "- name: ingest", "- name: Ingest"}}, nil, "front.routes[2].name"},
		{"forward auth without address", []edit{{sp, "forward_auth: { address_input: AUTH_ADDRESS, required: false, ", "forward_auth: { "}}, nil, "front.routes[1].forward_auth.address_input: is required"},
		{"forward auth of two services", []edit{{sp, "forward_auth: { service: api:9090, uri: /api/v1/auth, ", "forward_auth: { service: api:9090, uri: /api/v1/auth, address_input: AUTH_ADDRESS, "}}, nil, "front.routes[5].forward_auth.service: and address_input both say which service is asked"},
		{"forward auth required of a service", []edit{{sp, "forward_auth: { service: api:9090, uri: /api/v1/auth, ", "forward_auth: { service: api:9090, uri: /api/v1/auth, required: true, "}}, nil, "front.routes[5].forward_auth.required: is for address_input"},
		{"forward auth service without a port", []edit{{sp, "forward_auth: { service: api:9090, uri: /api/v1/auth, ", "forward_auth: { service: api, uri: /api/v1/auth, "}}, nil, "front.routes[5].forward_auth.service: \"api\" must be <service>:<port>"},
		{"forward auth service port range", []edit{{sp, "forward_auth: { service: api:9090, uri: /api/v1/auth, ", "forward_auth: { service: api:70000, uri: /api/v1/auth, "}}, nil, "front.routes[5].forward_auth.service: 70000 is not a port"},
		{"forward auth service unknown", []edit{{sp, "forward_auth: { service: api:9090, uri: /api/v1/auth, ", "forward_auth: { service: identity:9090, uri: /api/v1/auth, "}}, nil, "front.routes[5].forward_auth.service: service \"identity\" is not in"},
		{"forward auth service at an input's uri", []edit{{sp, "uri: /api/v1/auth, ", "uri_input: AUTH_URI, "}}, nil, "front.routes[5].forward_auth.uri_input: is for address_input"},
		{"forward auth of two uris", []edit{{sp, "uri_input: AUTH_URI, ", "uri: /auth, uri_input: AUTH_URI, "}}, nil, "front.routes[1].forward_auth.uri: and uri_input both say where"},
		{"forward auth uri not a path", []edit{{sp, "forward_auth: { service: api:9090, uri: /api/v1/auth, ", "forward_auth: { service: api:9090, uri: api/v1/auth, "}}, nil, "front.routes[5].forward_auth.uri: \"api/v1/auth\" is not a path"},
		{"forward auth required but never asked", []edit{{sp, "address_input: AUTH_ADDRESS, required: false", "address_input: AUTH_ADDRESS, required: true"}}, nil, "front.routes[1].forward_auth.address_input: AUTH_ADDRESS is advanced, never asked"},
		{"forward auth address no input", []edit{{sp, "address_input: AUTH_ADDRESS", "address_input: AUTH_HOST"}}, nil, "forward_auth.address_input: AUTH_HOST is not an input"},
		{"forward auth uri no input", []edit{{sp, "uri_input: AUTH_URI", "uri_input: AUTH_PATH"}}, nil, "forward_auth.uri_input: AUTH_PATH is not an input"},
		{"copy header not a name", []edit{{sp, "uri_input: AUTH_URI, copy_headers: [X-Auth-Request-User]", "uri_input: AUTH_URI, copy_headers: [X-Auth-Request-User:]"}}, nil, `forward_auth.copy_headers: "X-Auth-Request-User:" is not a header name`},
		{"allow input no input", []edit{{sp, "allow_input: INGEST_SOURCES", "allow_input: SOURCES"}}, nil, "front.routes[2].allow_input: SOURCES is not an input"},
		{"allow input not on docker", []edit{{sp, `default: "0.0.0.0/0, ::/0", shapes: [docker, kairos]`, `default: "0.0.0.0/0, ::/0", shapes: [kubernetes]`}}, nil, "INGEST_SOURCES is not an input of the docker shape"},
		{"allow input not on kairos", []edit{{sp, `default: "0.0.0.0/0, ::/0", shapes: [docker, kairos]`, `default: "0.0.0.0/0, ::/0", shapes: [docker]`}}, nil, "INGEST_SOURCES is not an input of the kairos shape"},
		{"allow input asked in one mode", []edit{{sp, `default: "0.0.0.0/0, ::/0", shapes`, `default: "0.0.0.0/0, ::/0", when: tls, shapes`}}, nil, "INGEST_SOURCES is asked only when tls"},
		{"allow input advanced", []edit{{sp, `default: "0.0.0.0/0, ::/0", shapes`, `advanced: true, shapes`}}, nil, "INGEST_SOURCES is advanced, never asked"},
		{"allow input required", []edit{{sp, `default: "0.0.0.0/0, ::/0", shapes`, `required: true, shapes`}}, nil, "INGEST_SOURCES is required: empty is how the front"},
		{"publish ca volume undeclared", []edit{{sp, "publish_ca: { volume: ca }", "publish_ca: { volume: cacerts }"}}, nil, `front.publish_ca.volume: "cacerts" is not a volume`},
		{"publish ca volume of root", []edit{{sp, "    ca:       { keep_on_reset: true }", "    ca:       { uid: 0, keep_on_reset: true }"}}, nil, "front.publish_ca.volume: ca's uid is 0 (data.volumes.ca.uid): the front"},
		{"publish ca without a CA mode", []edit{{sp, "tls_modes: [acme, dns-cloudflare, byo, internal, none]", "tls_modes: [acme, dns-cloudflare, none]"}}, nil, "front.publish_ca: no mode offered has a CA to publish"},
		{"advanced with default", []edit{{sp, `prompt: "Log level (debug, info, warning)", advanced: true`, `prompt: "Log level (debug, info, warning)", default: info, advanced: true`}}, nil, "inputs[9].advanced: an advanced input is never asked"},
		{"advanced without compose default", []edit{{cp, "${LOG_LEVEL:-info}", "${LOG_LEVEL}"}}, nil, "${LOG_LEVEL} is an advanced input, recorded only when given"},
		{"rotation unread", []edit{{cp, "      INTERNAL_SERVICE_SECRET_PREVIOUS: ${INTERNAL_SERVICE_SECRET_PREVIOUS}\n", ""}}, nil, "secrets[2].rotation: deploy/compose.yaml reads no ${INTERNAL_SERVICE_SECRET_PREVIOUS} (nor ${INTERNAL_SERVICE_SECRET_ACCEPTED}, either of them)"},
		{"rotation accepted name taken", []edit{{sp, "  - { key: LOG_LEVEL, ", "  - { key: INTERNAL_SERVICE_SECRET_ACCEPTED, prompt: x }\n  - { key: LOG_LEVEL, "}}, nil, "INTERNAL_SERVICE_SECRET_ACCEPTED is already declared as a rotated secret's other accepted value"},
		{"rotation name taken", []edit{{sp, "  - { key: LOG_LEVEL, ", "  - { key: INTERNAL_SERVICE_SECRET_NEXT, prompt: x }\n  - { key: LOG_LEVEL, "}}, nil, "INTERNAL_SERVICE_SECRET_NEXT is already declared as a rotated secret's next value"},
		{"duplicate route", []edit{{sp, "- name: ingest", "- name: api"}}, nil, "duplicate route"},
		{"bad domain input", []edit{{sp, "domain_input: INGEST_DOMAIN", "domain_input: ingest-domain"}}, nil, "not an environment variable name"},
		{"bad upstream", []edit{{sp, "upstream: ingest:8080", "upstream: ingest"}}, nil, "must be <service>:<port>"},
		{"bad header", []edit{{sp, "strip_headers: [X-Auth-Request-*, X-Atlas-Tenant]\n    - name: api", "strip_headers: [\"X Bad\"]\n    - name: api"}}, nil, "not a header name"},
		{"loopback names no route", []edit{{sp, "account: 9093 }", "account: 9093, admin: 8081 }"}}, nil, "loopback_ports.admin"},
		{"loopback bad port", []edit{{sp, "account: 9093 }", "account: 80800 }"}}, nil, "80800 is not a TCP port"},
		{"health unknown provider", []edit{{sp, "provider: http-json", "provider: grpc"}}, nil, "health: unknown provider"},
		{"health no expect", []edit{{sp, "  expect: { status: ready }\n", ""}}, nil, "expect is required"},
		{"health bad port", []edit{{sp, "  port: 9090\n  path: /ready", "  port: 0\n  path: /ready"}}, nil, "is not a TCP port"},
		{"engine", []edit{{sp, "engine: postgres", "engine: mysql"}}, nil, "only postgres"},
		{"database name", []edit{{sp, "  name: atlas\n  roles", "  roles"}}, nil, "database.name"},
		{"database roles", []edit{{sp, "roles: { migrate: atlas, app: atlas_app }", "roles: { migrate: atlas }"}}, nil, "migrate and app"},
		{"database service", []edit{{sp, "  service: postgres\n  name: atlas", "  name: atlas"}}, nil, "database.service: is required"},
		{"barrier without $1", []edit{{sp, "WHERE version > $1 AND", "WHERE version > 0 AND"}}, nil, "$1"},
		{"sql without current", []edit{{sp, "    current: \"SELECT max(version) FROM schema_migrations WHERE success\"\n", ""}}, nil, "current is required"},
		{"negative uid", []edit{{sp, "spool:    { uid: 65532 }", "spool:    { uid: -1 }"}}, nil, "uid must be 0 to 4294967294"},
		{"uid past the range", []edit{{sp, "spool:    { uid: 65532 }", "spool:    { uid: 4294967295 }"}}, nil, "uid must be 0 to 4294967294"},
		{"data volume undeclared", []edit{{sp, "spool:    { uid: 65532 }", "spool:    { uid: 65532 }\n    cache:    { uid: 1 }"}}, nil, `data.volumes.cache: "cache" is not a volume deploy/compose.yaml declares`},
		{"reset external", []edit{{cp, "  spool: {}\n", "  spool: { external: true }\n"}}, nil, `data.reset: "spool" is an external volume, which Compose does not own: reset-db does not delete it`},
		{"reset external string", []edit{{cp, "  spool: {}\n", "  spool: { external: \"${SPOOL_EXTERNAL}\" }\n"}}, nil, `data.reset: "spool" is an external volume`},
		{"reset interpolated name", []edit{{cp, "  spool: {}\n", "  spool: { name: \"${SPOOL}\" }\n"}}, nil, `data.reset: "spool" is named "${SPOOL}", which Compose interpolates: reset-db does not delete it`},
		{"reset keeps", []edit{{sp, "reset: [postgres, spool]", "reset: [postgres, ca]"}}, nil, "keep_on_reset"},
		{"secret key name", []edit{{sp, "key: APP_DB_PASSWORD", "key: app-db"}}, nil, "not an environment variable name"},
		{"input without prompt", []edit{{sp, `prompt: "Organisation name",        required: true`, `required: true`}}, nil, "prompt: is required"},
		{"required and optional", []edit{{sp, `prompt: "Organisation name",        required: true`, `prompt: "x", required: true, optional: true`}}, nil, "exclusive"},
		{"extension bad name", []edit{{sp, "name: atlas-search,", "name: Atlas_Search,"}}, nil, `extensions[0].name: "Atlas_Search" must be an app name`},
		{"extension is the project", []edit{{sp, "name: atlas-search,", "name: atlas,"}}, nil, `extensions[0].name: "atlas" is this project`},
		{"extension twice", []edit{{sp, "  - { name: atlas-search, input: SEARCH_URL, key_input: SEARCH_KEY, prompt: \"Full-text search over the events\" }\n", "  - { name: atlas-search, input: SEARCH_URL, key_input: SEARCH_KEY, prompt: \"Full-text search over the events\" }\n  - { name: atlas-search, input: LOG_LEVEL, prompt: x }\n"}}, nil, `extensions[1].name: duplicate extension "atlas-search"`},
		{"extension without prompt", []edit{{sp, `key_input: SEARCH_KEY, prompt: "Full-text search over the events" }`, `key_input: SEARCH_KEY }`}}, nil, "extensions[0].prompt: is required"},
		{"extension without input", []edit{{sp, "input: SEARCH_URL, key_input", "key_input"}}, nil, "extensions[0].input: is required"},
		{"extension input unknown", []edit{{sp, "input: SEARCH_URL, key_input", "input: SEARCH_ADDR, key_input"}}, nil, `extensions[0].input: "SEARCH_ADDR" is not an input`},
		{"extension input not optional", []edit{{sp, `prompt: "Search service URL (empty: no search)", optional: true`, `prompt: "Search service URL (empty: no search)"`}}, nil, "extensions[0].input: SEARCH_URL must be an optional, non-secret input"},
		{"extension input secret", []edit{{sp, `prompt: "Search service URL (empty: no search)", optional: true`, `prompt: "Search service URL (empty: no search)", optional: true, secret: true`}}, nil, "extensions[0].input: SEARCH_URL must be an optional, non-secret input"},
		{"extension input unread", []edit{{cp, "      SEARCH_URL: ${SEARCH_URL:-}\n", ""}}, nil, "extensions[0].input: SEARCH_URL is read by no compose service and no hook"},
		{"extension key unknown", []edit{{sp, "key_input: SEARCH_KEY,", "key_input: SEARCH_TOKEN,"}}, nil, `extensions[0].key_input: "SEARCH_TOKEN" is not an input`},
		{"extension key not secret", []edit{{sp, `prompt: "Search service key",       secret: true, optional: true`, `prompt: "Search service key", optional: true`}}, nil, "extensions[0].key_input: SEARCH_KEY must be an optional secret input"},
		{"extension key not optional", []edit{{sp, `prompt: "Search service key",       secret: true, optional: true`, `prompt: "Search service key", secret: true`}}, nil, "extensions[0].key_input: SEARCH_KEY must be an optional secret input"},
		{"extension input taken", []edit{{sp, "key_input: SEARCH_KEY,", "key_input: SEARCH_URL,"}}, nil, "extensions[0].key_input: SEARCH_URL is already the input of the extension atlas-search"},
		{"extension input advanced", []edit{{sp, `prompt: "Search service URL (empty: no search)", optional: true`, `prompt: "Search service URL (empty: no search)", optional: true, advanced: true`}}, nil, "extensions[0].input: SEARCH_URL must be asked on every install (no advanced, no when)"},
		{"extension input in one mode", []edit{{sp, `prompt: "Search service URL (empty: no search)", optional: true`, `prompt: "Search service URL (empty: no search)", optional: true, when: tls`}}, nil, "extensions[0].input: SEARCH_URL must be asked on every install (no advanced, no when)"},
		{"extension key on other shapes", []edit{{sp, `prompt: "Search service key",       secret: true, optional: true`, `prompt: "Search service key", secret: true, optional: true, shapes: [docker]`}}, nil, "extensions[0].key_input: SEARCH_KEY must be asked wherever SEARCH_URL is"},
		{"extension key advanced", []edit{{sp, `prompt: "Search service key",       secret: true, optional: true`, `prompt: "Search service key", secret: true, optional: true, advanced: true`}}, nil, "extensions[0].key_input: SEARCH_KEY must be asked wherever SEARCH_URL is"},
		{"extension input with a default", []edit{{sp, `prompt: "Search service URL (empty: no search)", optional: true`, `prompt: "Search service URL (empty: no search)", optional: true, default: "http://search:7700"`}}, nil, "extensions[0].input: SEARCH_URL must have no default"},
		{"extension key unread", []edit{{cp, "      SEARCH_KEY: ${SEARCH_KEY:-}\n", ""}}, nil, "extensions[0].key_input: SEARCH_KEY is read by no compose service and no hook"},
		{"service with a profile", []edit{{cp, "      SUPPORT_EMAIL: ${SUPPORT_EMAIL:-}\n", "      SUPPORT_EMAIL: ${SUPPORT_EMAIL:-}\n    profiles: [debug]\n"}}, nil, "services.ui.profiles: no input turns debug on"},
		{"profile of no service", []edit{{cp, "    profiles: [relay]\n", ""}}, nil, "inputs[14].profile: no service of deploy/compose.yaml has the profile relay"},
		{"profile input required", []edit{{sp, "optional: true, profile: relay", "required: true, profile: relay"}}, nil, "a required input always turns relay on"},
		{"profile name", []edit{{sp, "profile: relay,", "profile: -relay,"}, {cp, "profiles: [relay]", "profiles: [-relay]"}}, nil, `"-relay" is not a compose profile name`},
		{"l4 bad name", []edit{{sp, "name: echo,     protocol", "name: Echo,     protocol"}}, nil, `l4.routes[0].name: "Echo" must be 1 to 15`},
		{"l4 name twice", []edit{{sp, "name: echo-udp, protocol: udp", "name: echo, protocol: udp"}}, nil, `l4.routes[1].name: "echo" is already another L4 route's name`},
		{"l4 name of a front route", []edit{{sp, "name: echo-udp, protocol: udp", "name: api, protocol: udp"}}, nil, `l4.routes[1].name: "api" is already a front route's name`},
		{"l4 name too long", []edit{{sp, "name: echo-udp, protocol: udp", "name: echo-udp-streams, protocol: udp"}}, nil, `"echo-udp-streams" must be 1 to 15`},
		{"l4 name with two hyphens", []edit{{sp, "name: echo-udp, protocol: udp", "name: echo--udp, protocol: udp"}}, nil, `"echo--udp" must be 1 to 15`},
		{"l4 name with an underscore", []edit{{sp, "name: echo-udp, protocol: udp", "name: echo_udp, protocol: udp"}}, nil, `"echo_udp" must be 1 to 15`},
		{"l4 protocol", []edit{{sp, "protocol: udp, port: 17007", "protocol: sctp, port: 17007"}}, nil, `l4.routes[1].protocol: "sctp": expected tcp or udp`},
		{"l4 port range", []edit{{sp, "protocol: udp, port: 17007", "protocol: udp, port: 65536"}}, nil, "l4.routes[1].port: 65536 is not a port"},
		{"l4 port twice", []edit{{sp, "protocol: udp, port: 17007", "protocol: tcp, port: 17007"}}, nil, "l4.routes[1].port: tcp/17007 is route echo's port"},
		{"l4 on the front's port", []edit{{sp, "protocol: tcp, port: 17007", "protocol: tcp, port: 443"}}, nil, "l4.routes[0].port: tcp/443 is"},
		{"l4 on a moved front port", []edit{{sp, "https_port: 443", "https_port: 17007"}}, nil, "tcp/17007 is the front's HTTPS port"},
		{"l4 on acme's port", []edit{{sp, "http_port: 80 ", "http_port: 8080 "}, {sp, "protocol: tcp, port: 17007", "protocol: tcp, port: 80"}}, nil, "tcp/80 is acme's HTTP challenge port"},
		{"l4 on a loopback port", []edit{{sp, "protocol: tcp, port: 17007", "protocol: tcp, port: 3000"}}, nil, "tcp/3000 is route console's loopback port"},
		{"front ports equal", []edit{{sp, "https_port: 443", "https_port: 80"}}, nil, "front.https_port: 80 is the HTTP port too"},
		{"front port range", []edit{{sp, "http_port: 80 ", "http_port: 70000 "}}, nil, "front.http_port: 70000 is not a TCP port"},
		{"l4 upstream syntax", []edit{{sp, "upstream: echo:17007, allow", "upstream: echo, allow"}}, nil, `l4.routes[1].upstream: "echo" must be <service>:<port>`},
		{"l4 upstream port", []edit{{sp, "upstream: echo:17007, allow", "upstream: echo:0, allow"}}, nil, "l4.routes[1].upstream: 0 is not a port"},
		{"l4 upstream service", []edit{{sp, "upstream: echo:17007, allow", "upstream: echoes:17007, allow"}}, nil, `l4.routes[1].upstream: service "echoes"`},
		{"l4 address not an input", []edit{{sp, "address_input: ECHO_ADDRESS", "address_input: NOPE"}}, nil, "l4.routes[0].address_input: NOPE is not an input"},
		{"l4 address secret", []edit{{sp, `"Host name or address clients dial the echo service at", default: localhost,`, `"Host name or address clients dial the echo service at", secret: true,`}}, nil, "ECHO_ADDRESS is secret"},
		{"l4 address default", []edit{{sp, "echo service at\", default: localhost,", "echo service at\", default: \"localhost:17007\","}}, nil, `ECHO_ADDRESS's default: "localhost:17007" is not a host name`},
		{"l4 var of no route", []edit{{cp, "${STOWAGE_L4_ECHO}", "${STOWAGE_L4_ECHO_UDP}"}}, nil, "STOWAGE_L4_ECHO_UDP names no L4 route with an address_input"},
		{"client auth without a TLS mode", []edit{{sp, "tls_modes: [acme, dns-cloudflare, byo, internal, none]", "tls_modes: [none]"}}, nil, "front.routes[3].client_auth: no TLS mode is offered"},
		{"l4 bind not an input", []edit{{sp, "bind_input: ECHO_BIND", "bind_input: NOPE"}}, nil, "l4.routes[0].bind_input: NOPE is not an input"},
		{"l4 bind asked", []edit{{sp, `(every address when empty)", advanced: true,`, `(every address when empty)",`}}, nil, "l4.routes[0].bind_input: ECHO_BIND must be advanced"},
		{"l4 bind secret", []edit{{sp, `(every address when empty)", advanced: true,`, `(every address when empty)", advanced: true, secret: true,`}}, nil, "ECHO_BIND is secret: the ports the stack publishes show it"},
		{"l4 allow not an input", []edit{{sp, "allow_input: ECHO_SOURCES", "allow_input: NOPE"}}, nil, "l4.routes[1].allow_input: NOPE is not an input"},
		{"l4 allow not asked on docker", []edit{{sp, `default: "0.0.0.0/0 ::/0", shapes: [docker, kairos] }`, `default: "0.0.0.0/0 ::/0", shapes: [kairos] }`}}, nil, "ECHO_SOURCES must be asked on the docker and kairos shapes (shapes: [docker, kairos], with kubernetes too if the chart enforces it)"},
		{"l4 allow not asked on kairos", []edit{{sp, `default: "0.0.0.0/0 ::/0", shapes: [docker, kairos] }`, `default: "0.0.0.0/0 ::/0", shapes: [docker] }`}}, nil, "ECHO_SOURCES must be asked on the docker and kairos shapes"},
		{"l4 allow secret", []edit{{sp, `default: "0.0.0.0/0 ::/0", shapes: [docker, kairos] }`, `default: "0.0.0.0/0 ::/0", shapes: [docker, kairos], secret: true }`}}, nil, "ECHO_SOURCES is secret: the firewall's rules show it"},
		{"l4 allow advanced", []edit{{sp, `default: "0.0.0.0/0 ::/0", shapes: [docker, kairos] }`, `default: "0.0.0.0/0 ::/0", shapes: [docker, kairos], advanced: true }`}}, nil, "ECHO_SOURCES is advanced, never asked"},
		{"l4 allow by mode", []edit{{sp, `default: "0.0.0.0/0 ::/0", shapes: [docker, kairos] }`, `default: "0.0.0.0/0 ::/0", shapes: [docker, kairos], when: tls }`}}, nil, "ECHO_SOURCES is asked only when tls: the firewall reads it in every mode"},
		{"host network on the VM", []edit{{cp, "    command: [atlas-server, echo, \"17007\", \"17009\"]\n", "    command: [atlas-server, echo, \"17007\", \"17009\"]\n    network_mode: host\n"}}, nil, "services.echo.network_mode: host: the VM's firewall opens only what Stowage publishes"},
		{"host network inherited", []edit{{cp, "    command: [atlas-server, echo, \"17007\", \"17009\"]\n", "    command: [atlas-server, echo, \"17007\", \"17009\"]\n    network_mode: host\n"}, {cp, "  relay:\n", "  relay:\n    extends: echo\n"}}, nil, "services.relay.network_mode: host"},
		{"backup volume not declared", []edit{{sp, "volumes: [spool] ", "volumes: [spools] "}}, nil, `backup.volumes[0]: "spools" is not a volume deploy/compose.yaml declares`},
		{"backup volume external", []edit{{cp, "  spool: {}\n", "  spool: { external: true }\n"}}, nil, `backup.volumes[0]: "spool" is an external volume`},
		{"backup volume interpolated", []edit{{cp, "  spool: {}\n", "  spool: { name: \"${SPOOL}\" }\n"}}, nil, `backup.volumes[0]: "spool" is named "${SPOOL}", which Compose interpolates`},
		{"backup volume of the database", []edit{{sp, "volumes: [spool] ", "volumes: [spool, postgres] "}}, nil, `backup.volumes[1]: "postgres" is mounted by the database's service`},
		{"backup volume key", []edit{{sp, "volumes: [spool] ", "volumes: [\"../spool\"] "}}, nil, `backup: pg-age-rclone: volumes[0] "../spool" is not a compose volume's key`},
		{"backup volume twice", []edit{{sp, "volumes: [spool] ", "volumes: [spool, spool] "}}, nil, `backup: pg-age-rclone: volumes[1] "spool" is listed twice`},
		{"published port on the VM", []edit{{cp, "    command: [atlas-server, echo, \"17007\", \"17009\"]\n", "    command: [atlas-server, echo, \"17007\", \"17009\"]\n    ports: [\"17008:17007\"]\n"}}, nil, "services.echo.ports: the VM's firewall opens only what Stowage publishes"},
		{"profile on kubernetes only", []edit{{sp, "profile: relay, shapes: [docker, kairos]", "profile: relay, shapes: [kubernetes]"}}, nil, "this input is asked on neither"},
		{"endpoint no route", []edit{{sp, "endpoint: api\n", "endpoint: admin\n"}}, nil, `endpoint: "admin" is not a route of front.routes (console, api, ingest, ops, status, account)`},
		{"bad when", []edit{{sp, "when: tls,", "when: always,"}}, nil, "expected tls or loopback"},
		{"bad shape", []edit{{sp, "shapes: [docker, kairos] }\n  - { key: ADMIN_EMAIL", "shapes: [docker, nomad] }\n  - { key: ADMIN_EMAIL"}}, nil, "unknown shape"},
		{"unknown image var", []edit{{cp, "ATLAS_VERSION: ${STOWAGE_PROJECT_VERSION}", "ATLAS_VERSION: ${STOWAGE_IMAGE_TYPO}"}}, nil, "STOWAGE_IMAGE_TYPO names no image"},
		{"required var undeclared", []edit{{cp, "${SEARCH_KEY:-}", "${UPSTREAM_KEY:?set the upstream key}"}}, nil, "${UPSTREAM_KEY} has no default"},
		{"nested var undeclared", []edit{{cp, "${LOG_LEVEL:-info}", "${LOG_LEVEL:-${LOG_FALLBACK}}"}}, nil, "${LOG_FALLBACK} has no default"},
		{"block scalar var", []edit{{cp, "      SUPPORT_EMAIL: ${SUPPORT_EMAIL:-}\n", "      SUPPORT_EMAIL: ${SUPPORT_EMAIL:-}\n    command: |\n      # ${SEARCH_TOKEN}\n      run\n"}}, nil, "${SEARCH_TOKEN} has no default"},
		{"provision cmd", []edit{{sp, "    cmd: [provision.py]\n", ""}}, nil, "cmd is required"},
		{"provision outputs path", []edit{{sp, "outputs: credentials.txt", "outputs: ../credentials.txt"}}, nil, "must be a file name"},
		{"disk pressure order", []edit{{sp, "soft_pct: 75", "soft_pct: 95"}}, nil, "soft_pct < hard_pct"},
		{"disk pressure secret", []edit{{sp, "auth_secret: INTERNAL_SERVICE_SECRET", "auth_secret: NOPE"}}, nil, "is not a secret"},
		{"disk pressure https", []edit{{sp, "post: http://api:9090", "post: https://api:9090"}}, nil, "must be an http:// URL"},
		{"disk pressure host", []edit{{sp, "post: http://api:9090", "post: http://api"}}, nil, "must name <service>:<port>"},
		{"disk pressure service", []edit{{sp, "post: http://api:9090", "post: http://admin:9090"}}, nil, `service "admin"`},
		{"backup default profile", []edit{{sp, "default_profile: full", "default_profile: nightly"}}, nil, "is not a profile"},
		{"backup profile shape", []edit{{sp, "    full: all\n", "    full: everything\n"}}, nil, "must be \"all\", a table list, or { exclude"},
		{"backup exclude pattern", []edit{{sp, "lean: { exclude: [events", "lean: { exclude: [events-x"}}, nil, "is not a table pattern"},
		{"backup profile name", []edit{{sp, "    config: [organisations", "    con-fig: [organisations"}}, nil, "lowercase letters and digits"},
		{"postgres mode", []edit{{sp, "postgres_modes: [embedded, external]", "postgres_modes: [rds]"}}, nil, "unknown mode \"rds\""},
		{"guarded empty", []edit{{sp, "guarded: [api, ops, account, echo-udp]", "guarded: []"}}, nil, "stowage.yaml:261: shapes.kubernetes.guarded is written with nothing under it"},
		{"guarded twice", []edit{{sp, "guarded: [api, ops, account, echo-udp]", "guarded: [api, api]"}}, nil, "shapes.kubernetes.guarded[1]: api is given twice"},
		{"guarded no route", []edit{{sp, "guarded: [api, ops, account, echo-udp]", "guarded: [metrics]"}}, nil, "shapes.kubernetes.guarded[0]: metrics is neither a front route (front.routes[].name) nor an L4 route"},
		{"guarded no guard", []edit{{sp, "guarded: [api, ops, account, echo-udp]", "guarded: [console]"}}, nil, "shapes.kubernetes.guarded[0]: console: the route has no guard"},
		{"guarded key", []edit{{sp, "guarded: [api, ops, account, echo-udp]", "guard: [api, ops, echo-udp]"}}, nil, "field guard not found"},
		{"unserved empty", []edit{{sp, "unserved: [ingest]", "unserved: []"}}, nil, "stowage.yaml:260: shapes.kubernetes.unserved is written with nothing under it"},
		{"unserved twice", []edit{{sp, "unserved: [ingest]", "unserved: [ingest, ingest]"}}, nil, "shapes.kubernetes.unserved[1]: ingest is given twice"},
		{"unserved no route", []edit{{sp, "unserved: [ingest]", "unserved: [metrics]"}}, nil, "shapes.kubernetes.unserved[0]: metrics is neither a front route (front.routes[].name) nor an L4 route"},
		{"unserved no guard", []edit{{sp, "unserved: [ingest]", "unserved: [status]"}}, nil, "shapes.kubernetes.unserved[0]: status: the route has no guard"},
		{"guarded L4 no guard", []edit{{sp, "guarded: [api, ops, account, echo-udp]", "guarded: [api, ops, echo]"}}, nil, "shapes.kubernetes.guarded[2]: echo: the route has no guard"},
		{"unserved L4 no guard", []edit{{sp, "unserved: [ingest]", "unserved: [echo-tls]"}}, nil, "shapes.kubernetes.unserved[0]: echo-tls: the route has no guard"},
		{"unserved and guarded L4", []edit{{sp, "unserved: [ingest]", "unserved: [ingest, echo-udp]"}}, nil, "shapes.kubernetes.guarded[3]: echo-udp is in shapes.kubernetes.unserved too"},
		{"unserved and guarded", []edit{{sp, "guarded: [api, ops, account, echo-udp]", "guarded: [api, ops, ingest]"}}, nil, "shapes.kubernetes.guarded[2]: ingest is in shapes.kubernetes.unserved too"},
		{"kairos base", []edit{{sp, "    base: " + kbase + "\n", ""}}, nil, "shapes.kairos.base: is required"},
		{"kairos init", []edit{{sp, "    kairos_init: " + kinit + "\n", ""}}, nil, "shapes.kairos.kairos_init: is required"},
		{"kairos base unpinned", []edit{{sp, "base: " + kbase, "base: " + unpinned(kbase)}}, nil, `shapes.kairos.base: "` + unpinned(kbase) + `" must be pinned by digest`},
		{"kairos init unpinned", []edit{{sp, kinit, unpinned(kinit)}}, nil, `"` + unpinned(kinit) + `" must be pinned by digest`},
		{"pull shares the push token", []edit{{sp, "token_env: STOWAGE_PULL_TOKEN", "token_env: STOWAGE_PUSH_TOKEN"}}, nil, "registry.pull: token_env STOWAGE_PUSH_TOKEN is registry.push's"},
		{"pull is the push docker config", []edit{{sp, "pull: { provider: token, user: atlas-pull, token_env: STOWAGE_PULL_TOKEN }", "pull: { provider: docker-config, config: ci }"}, {sp, "push: { provider: token, user: publisher, token_env: STOWAGE_PUSH_TOKEN }", "push: { provider: docker-config, config: ci/ }"}}, nil, "registry.pull: is registry.push's Docker config"},
		{"cloud", []edit{{sp, "cloud_publish: [aws, azure, gcp]", "cloud_publish: [ovh]"}}, nil, "unknown cloud"},
		{"kairos disks policy", []edit{{sp, "disks: opt-in", "disks: sometimes"}}, nil, `shapes.kairos.disks: unknown policy "sometimes" (always, opt-in)`},
		{"host api service", []edit{{sp, hostAPI, "host_api: { admin: [status] }"}}, nil, `shapes.kairos.host_api: service "admin" is not in`},
		{"host api service listed", []edit{{sp, hostAPI, "host_api: [admin]"}}, nil, `shapes.kairos.host_api: service "admin" is not in`},
		{"host api twice", []edit{{sp, hostAPI, "host_api: [api, api]"}}, nil, `service "api" is named twice`},
		{"host api one variable", []edit{{sp, hostAPI, "host_api: [a-b, a_b]"}}, nil, `shapes.kairos.host_api: "a-b" and "a_b" both give STOWAGE_HOST_TOKEN_A_B`},
		{"host api no group", []edit{{sp, hostAPI, "host_api: { api: [] }"}}, nil, "shapes.kairos.host_api.api: is empty"},
		{"host api null group", []edit{{sp, hostAPI, "host_api: { api: }"}}, nil, "shapes.kairos.host_api.api: is empty"},
		{"host api unknown group", []edit{{sp, hostAPI, "host_api: { api: [status, admin] }"}}, nil, `shapes.kairos.host_api.api: unknown group "admin" (status, sets, backup, network, lifecycle)`},
		{"host api group twice", []edit{{sp, hostAPI, "host_api: { api: [status, status] }"}}, nil, "shapes.kairos.host_api.api: status is given twice"},
		{"module name", []edit{{sp, "    pcspkr: {", "    pc-spkr: {"}}, nil, "host.modules.pc-spkr: not a kernel module's name"},
		{"module loaded and blocked", []edit{{sp, "pcspkr: { block: true,", "pcspkr: { block: true, load: true,"}}, nil, "host.modules.pcspkr: is both loaded and blocked"},
		{"module blocked with options", []edit{{sp, "pcspkr: { block: true,", "pcspkr: { block: true, options: { x: \"1\" },"}}, nil, "host.modules.pcspkr.options: a blocked module takes no options"},
		{"module says nothing", []edit{{sp, "tcp_diag: { load: true,", "tcp_diag: {"}}, nil, "host.modules.tcp_diag: says nothing"},
		{"module without a reason", []edit{{sp, "reason: a VM has no speaker", "reason: \" \""}}, nil, "host.modules.pcspkr.reason: is required"},
		{"module reason on two lines", []edit{{sp, "reason: a VM has no speaker", "reason: \"a VM\\nhas no speaker\""}}, nil, "host.modules.pcspkr.reason: one line"},
		{"module option name", []edit{{sp, "redirect_always_follow: \"Y\"", "redirect-always-follow: \"Y\""}}, nil, `host.modules.overlay.options: "redirect-always-follow" is not a module parameter's name`},
		{"module option value", []edit{{sp, "redirect_always_follow: \"Y\"", "redirect_always_follow: \"Y N\""}}, nil, `host.modules.overlay.options.redirect_always_follow: "Y N": letters`},
		{"package of the bundle's own", []edit{{sp, "    tcpdump: {", "    linux-image-generic: {"}}, nil, "host.packages.linux-image-generic: is the OS bundle's own (linux-image)"},
		{"package taking every link", []edit{{sp, "    tcpdump: {", "    connman: {"}}, nil, "host.packages.connman: its service configures every network interface, which are networkd's on the OS bundle: leave it out"},
		{"package taking every link, with its client alone", []edit{{sp, "    tcpdump: {", "    dhcpcd: {"}}, nil, "host.packages.dhcpcd: its service configures every network interface, which are networkd's on the OS bundle: declare dhcpcd-base"},
		{"package name", []edit{{sp, "    tcpdump: {", "    -tcpdump: {"}}, nil, "host.packages.-tcpdump: not a package's name"},
		{"package without a reason", []edit{{sp, "reason: \"capture on the VM's interfaces\"", "reason: \"\""}}, nil, "host.packages.tcpdump.reason: is required"},
		{"firmware path", []edit{{sp, "    intel/ice/ddp/ice.pkg: {", "    intel/../ice.pkg: {"}}, nil, "host.firmware.intel/../ice.pkg: not a firmware file's path under /lib/firmware"},
		{"interface name", []edit{{sp, "    edge:   ", "    Edge:   "}, {sp, "interfaces: [edge] }", "interfaces: [Edge] }"}, {sp, "{ interface: edge, address_input", "{ interface: Edge, address_input"}}, nil, "host.interfaces.Edge: not an interface's name"},
		{"interface named as the kernel names", []edit{{sp, "    vpn0: { kind: tun", "    eth1: { kind: tun"}}, nil, "host.interfaces.eth1: a name the kernel, udev or Docker gives"},
		{"interface named as a modem's link", []edit{{sp, "    vpn0: { kind: tun", "    qmimux0: { kind: tun"}}, nil, "host.interfaces.qmimux0: a name the kernel, udev or Docker gives"},
		{"interface named as a USB network link", []edit{{sp, "    vpn0: { kind: tun", "    usb0: { kind: tun"}}, nil, "host.interfaces.usb0: a name the kernel, udev or Docker gives"},
		{"a tun device a modem's", []edit{{sp, "vpn0: { kind: tun,", "vpn0: { kind: tun, device: rmnet0,"}}, nil, `host.interfaces.vpn0.device: "rmnet0" is a name the kernel, udev or Docker gives (rmnet<n>)`},
		{"a tun device a modem's multiplexed link", []edit{{sp, "vpn0: { kind: tun,", "vpn0: { kind: tun, device: mbimmux0.1,"}}, nil, `host.interfaces.vpn0.device: "mbimmux0.1" is a name the kernel, udev or Docker gives (mbimmux<n>)`},
		{"interface kind", []edit{{sp, "vpn0: { kind: tun,", "vpn0: { kind: bond,"}}, nil, `host.interfaces.vpn0.kind: "bond": nic (the default), tun, wifi, wwan or bridge`},
		{"no primary interface", []edit{{sp, "    uplink: { primary: true, ", "    uplink: { "}}, nil, "host.interfaces: 0 NICs are primary"},
		{"a primary tun", []edit{{sp, "vpn0: { kind: tun,", "vpn0: { kind: tun, primary: true,"}}, nil, "host.interfaces.vpn0.primary: a tun device a service opens is not the default route's"},
		{"an optional primary", []edit{{sp, "    uplink: { primary: true, ", "    uplink: { primary: true, optional: true, "}}, nil, "host.interfaces.uplink.optional: the primary NIC, the default route's, is every machine's"},
		{"a tun device's name", []edit{{sp, "vpn0: { kind: tun,", "vpn0: { kind: tun, device: \"a/b\","}}, nil, `host.interfaces.vpn0.device: "a/b": a device's name of 1 to 15`},
		{"a tun device of dots", []edit{{sp, "vpn0: { kind: tun,", "vpn0: { kind: tun, device: \"..\","}}, nil, `host.interfaces.vpn0.device: "..": a device's name`},
		{"a tun device of the host's", []edit{{sp, "vpn0: { kind: tun,", "vpn0: { kind: tun, device: eth0,"}}, nil, `host.interfaces.vpn0.device: "eth0" is a name the kernel, udev or Docker gives (eth…)`},
		{"a tun device of an option", []edit{{sp, "vpn0: { kind: tun,", "vpn0: { kind: tun, device: \"-vpn\","}}, nil, `host.interfaces.vpn0.device: "-vpn": a device's name`},
		{"a tun device too long", []edit{{sp, "vpn0: { kind: tun,", "vpn0: { kind: tun, device: ovl-0-0-0-0-0-0-0,"}}, nil, `host.interfaces.vpn0.device: "ovl-0-0-0-0-0-0-0": a device's name`},
		{"a tun device of another role's name", []edit{{sp, "vpn0: { kind: tun,", "vpn0: { kind: tun, device: uplink,"}}, nil, `host.interfaces.vpn0.device: "uplink" is the role uplink's name`},
		{"two tun roles of one device", []edit{{sp, "    vpn0: { kind: tun,", "    vpn1: { kind: tun, device: ovl, reason: r }\n    vpn0: { kind: tun, device: ovl,"}}, nil, `host.interfaces.vpn1.device: "ovl" is host.interfaces.vpn0.device too`},
		{"a NIC's device", []edit{{sp, "    uplink: { primary: true, ", "    uplink: { primary: true, device: ovl-0, "}}, nil, "host.interfaces.uplink.device: a tun role's"},
		{"an optional tun", []edit{{sp, "vpn0: { kind: tun,", "vpn0: { kind: tun, optional: true,"}}, nil, "host.interfaces.vpn0.optional: a NIC's: a tun device is its service's"},
		{"interface MTU", []edit{{sp, "      mtu: 1500\n", "      mtu: 1279\n"}}, nil, "host.interfaces.edge.mtu: 1279: 1280 to 9216"},
		{"routing setting", []edit{{sp, `FirewallMark: "0x1"`, `ExecStart: "0x1"`}}, nil, `host.interfaces.edge.routing_policy_rules[0]: "ExecStart" is not one of networkd's settings here`},
		{"routing value", []edit{{sp, `Table: "100" }]
      routes`, `Table: "100; x" }]
      routes`}}, nil, `host.interfaces.edge.routing_policy_rules[0].Table: "100; x": letters, digits`},
		{"route of a policy rule's key", []edit{{sp, "routes: [{ Type: local,", "routes: [{ FirewallMark: local,"}}, nil, `host.interfaces.edge.routes[0]: "FirewallMark" is not one of networkd's settings here`},
		{"uplinks empty", []edit{{sp, "  kernel_args:                                                 # the OS", "  uplinks: { order: [] }\n  kernel_args:                                                 # the OS"}}, nil, `host.uplinks.order: is empty: give the roles`},
		{"an undeclared uplink", []edit{{sp, "  kernel_args:                                                 # the OS", "  uplinks: { order: [wan] }\n  kernel_args:                                                 # the OS"}}, nil, `host.uplinks.order[0]: "wan" is not one of host.interfaces`},
		{"an uplink twice", []edit{{sp, "    edge:                                                      # the probes'", "    wan: { reason: r }\n    edge:                                                      # the probes'"}, {sp, "  kernel_args:                                                 # the OS", "  uplinks: { order: [wan, wan] }\n  kernel_args:                                                 # the OS"}}, nil, `host.uplinks.order[1]: wan is given twice`},
		{"the primary an uplink", []edit{{sp, "  kernel_args:                                                 # the OS", "  uplinks: { order: [uplink] }\n  kernel_args:                                                 # the OS"}}, nil, `host.uplinks.order: uplink is the primary NIC, the VM's way out as it is`},
		{"a tun uplink", []edit{{sp, "  kernel_args:                                                 # the OS", "  uplinks: { order: [vpn0] }\n  kernel_args:                                                 # the OS"}}, nil, `host.uplinks.order[0]: vpn0 is a tun device`},
		{"an uplink's MTU", []edit{{sp, "    edge:                                                      # the probes'", "    wan: { mtu: 1400, reason: r }\n    edge:                                                      # the probes'"}, {sp, "  kernel_args:                                                 # the OS", "  uplinks: { order: [wan] }\n  kernel_args:                                                 # the OS"}}, nil, `host.interfaces.wan.mtu: networkd's, and wan is an uplink`},
		{"an uplink's routes", []edit{{sp, "    edge:                                                      # the probes'", "    wan: { routes: [{ Destination: 10.1.0.0/16 }], reason: r }\n    edge:                                                      # the probes'"}, {sp, "  kernel_args:                                                 # the OS", "  uplinks: { order: [wan] }\n  kernel_args:                                                 # the OS"}}, nil, `host.interfaces.wan.routes: networkd's, and wan is an uplink`},
		{"an uplink's routing rules", []edit{{sp, "    edge:                                                      # the probes'", "    wan: { routing_policy_rules: [{ Table: \"7\" }], reason: r }\n    edge:                                                      # the probes'"}, {sp, "  kernel_args:                                                 # the OS", "  uplinks: { order: [wan] }\n  kernel_args:                                                 # the OS"}}, nil, `host.interfaces.wan.routing_policy_rules: networkd's, and wan is an uplink`},
		{"a service's address on an uplink", []edit{{sp, "  kernel_args:                                                 # the OS", "  uplinks: { order: [edge] }\n  kernel_args:                                                 # the OS"}}, nil, `services.relay.interface: edge is an uplink (host.uplinks)`},
		{"an uplink check over https", []edit{{sp, "    edge:                                                      # the probes'", "    wan: { reason: r }\n    edge:                                                      # the probes'"}, {sp, "  kernel_args:                                                 # the OS", "  uplinks: { order: [wan], check: \"https://example.org/\" }\n  kernel_args:                                                 # the OS"}}, nil, `host.uplinks.check: "https://example.org/": an http:// URL`},
		{"front on an undeclared interface", []edit{{sp, "  interfaces: [uplink] ", "  interfaces: [wan] "}}, nil, `front.interfaces[0]: "wan" is not one of host.interfaces`},
		{"front on an interface twice", []edit{{sp, "  interfaces: [uplink] ", "  interfaces: [uplink, uplink] "}}, nil, `front.interfaces[1]: uplink is given twice`},
		{"held port on a renamed bridge", []edit{{cp, "volumes:\n  postgres: {}\n", "networks:\n  default: { driver_opts: { com.docker.network.bridge.name: atlas0 } }\nvolumes:\n  postgres: {}\n"}}, nil, `networks.default sets com.docker.network.bridge.name atlas0, and the front is on it while front.interfaces holds its ports to interfaces`},
		{"held port on another driver", []edit{{cp, "volumes:\n  postgres: {}\n", "networks:\n  default: { driver: macvlan }\nvolumes:\n  postgres: {}\n"}}, nil, `networks.default is of the macvlan driver, and the front is on it`},
		{"held port on a routed gateway", []edit{{cp, "volumes:\n  postgres: {}\n", "networks:\n  default: { driver_opts: { com.docker.network.bridge.gateway_mode_ipv4: routed } }\nvolumes:\n  postgres: {}\n"}}, nil, `networks.default sets com.docker.network.bridge.gateway_mode_ipv4 routed, and the front is on it`},
		{"held upstream with its own address", []edit{{sp, "port: 17007, upstream: echo:17007, allow_input: ECHO_SOURCES", "port: 17007, upstream: relay:17007, allow_input: ECHO_SOURCES"}}, nil, `services.relay.interface: relay has an address of its own on edge, past what l4.routes[1].interfaces holds`},
		{"held port on a known option", []edit{{cp, "volumes:\n  postgres: {}\n", "networks:\n  default: { driver_opts: { com.docker.network.driver.mtu: \"1400\" } }\nvolumes:\n  postgres: {}\n"}, {sp, "  interfaces: [uplink] ", "  interfaces: [wan] "}}, nil, `front.interfaces[0]: "wan" is not one of host.interfaces`},
		{"held front of a TLS route", []edit{{sp, "  interfaces: [uplink]                                         # the front answers there alone: the VM's firewall, a Docker host's once consented\n", ""}, {sp, "      tls: { domain_input: ECHO_DOMAIN }", "      tls: { domain_input: ECHO_DOMAIN }\n      interfaces: [uplink]"}, {cp, "volumes:\n  postgres: {}\n", "networks:\n  default: { driver: macvlan }\nvolumes:\n  postgres: {}\n"}}, nil, `networks.default is of the macvlan driver, and the front is on it while l4.routes[2].interfaces holds`},
		{"held upstream's network_mode", []edit{{cp, "      ECHO_ENDPOINT: ${STOWAGE_L4_ECHO}\n", "      ECHO_ENDPOINT: ${STOWAGE_L4_ECHO}\n    network_mode: bridge\n"}}, nil, `services.echo.network_mode bridge: l4.routes[1].interfaces holds its ports to interfaces`},
		{"front on no interface", []edit{{sp, "  interfaces: [uplink] ", "  interfaces: [] "}}, nil, `front.interfaces: is empty: leave it out to open the front on every interface`},
		{"route on an undeclared interface", []edit{{sp, "interfaces: [edge] }", "interfaces: [edge, wan] }"}}, nil, `l4.routes[1].interfaces[1]: "wan" is not one of host.interfaces`},
		{"route on an interface twice", []edit{{sp, "interfaces: [edge] }", "interfaces: [edge, edge] }"}}, nil, "l4.routes[1].interfaces[1]: edge is given twice"},
		{"route on no interface", []edit{{sp, "interfaces: [edge] }", "interfaces: [] }"}}, nil, "l4.routes[1].interfaces: is empty: leave it out to open the route on every interface"},
		{"ethtool channels", []edit{{sp, "channels: { combined: max }", "channels: { combined: lots }"}}, nil, `host.interfaces.edge.ethtool.channels.combined: "lots": max, or a count`},
		{"ethtool feature", []edit{{sp, `features: { rx-gro-list: "off" }`, `features: { rx-gro-list: "maybe" }`}}, nil, `host.interfaces.edge.ethtool.features.rx-gro-list: "maybe": on or off`},
		{"ethtool on a tun", []edit{{sp, "vpn0: { kind: tun,", "vpn0: { kind: tun, ethtool: { eee: \"off\" },"}}, nil, "host.interfaces.vpn0.ethtool: a tun device has no NIC's settings"},
		{"service cpus", []edit{{sp, "echo: { cpus: 1, irq: on }", "echo: { cpus: 65, irq: on }"}}, nil, "services.echo.cpus: 65: whole cores, 1 to 64"},
		{"service cpus share percent 0", []edit{{sp, "api: { memory: { percent: 10, min: 256M }, cpus: { percent: 50, min: 1, max: 8 }", "api: { memory: { percent: 10, min: 256M }, cpus: { percent: 0 }"}}, nil, "percent: 0: a whole percent of the host's cores beside the one of CPU 0, 1 to 100"},
		{"service cpus share percent 101", []edit{{sp, "api: { memory: { percent: 10, min: 256M }, cpus: { percent: 50, min: 1, max: 8 }", "api: { memory: { percent: 10, min: 256M }, cpus: { percent: 101 }"}}, nil, "services.api.cpus.percent: 101: a whole percent"},
		{"service cpus share min 65", []edit{{sp, "api: { memory: { percent: 10, min: 256M }, cpus: { percent: 50, min: 1, max: 8 }", "api: { memory: { percent: 10, min: 256M }, cpus: { percent: 50, min: 65 }"}}, nil, "services.api.cpus.min: 65: whole cores, 1 to 64"},
		{"service cpus share max 65", []edit{{sp, "api: { memory: { percent: 10, min: 256M }, cpus: { percent: 50, min: 1, max: 8 }", "api: { memory: { percent: 10, min: 256M }, cpus: { percent: 50, max: 65 }"}}, nil, "services.api.cpus.max: 65: whole cores, 1 to 64"},
		{"service cpus share min over max", []edit{{sp, "api: { memory: { percent: 10, min: 256M }, cpus: { percent: 50, min: 1, max: 8 }", "api: { memory: { percent: 10, min: 256M }, cpus: { percent: 50, min: 3, max: 2 }"}}, nil, "services.api.cpus.min: 3: over the share's max 2, which it would always win over"},
		{"service cpus shares over 100", []edit{{sp, "echo: { cpus: 1, irq: on }", "echo: { cpus: { percent: 51 }, irq: on }"}}, nil, "services: the shares of the host's cores (api 50 %, echo 51 %) total 101 %, over 100: lower them"},
		{"service cpus shares at 100 beside a count", []edit{{sp, "cpus: { percent: 50, min: 1, max: 8 }, feeds", "cpus: { percent: 100 }, feeds"}}, nil, "services: the shares of the host's cores (api 100 %) total 100 %, which leaves none for the cores echo ask (cpus: N): lower them"},
		{"service irq", []edit{{sp, "echo: { cpus: 1, irq: on }", "echo: { cpus: 1, irq: maybe }"}}, nil, `services.echo.irq: "maybe": off`},
		{"service irq without cpus", []edit{{sp, "echo: { cpus: 1, irq: on }", "echo: { irq: on }"}}, nil, "services.echo.irq: is about the service's cores: give it cpus"},
		{"service of no compose service", []edit{{sp, "echo: { cpus: 1, irq: on }", "echoes: { cpus: 1 }"}}, nil, `services.echoes: service "echoes" is not in deploy/compose.yaml`},
		{"service nftables table of another name", []edit{{"deploy/ingest.nft", "table inet ingest {", "table inet other {"}}, nil, `services.ingest.nftables.files.observe: deploy/ingest.nft: does not start with "table inet ingest {"`},
		{"service nftables beyond its table", []edit{{"deploy/ingest.nft", "\t\tip saddr @probes counter\n", "\t\tip saddr @probes counter\n\t\tinclude \"/etc/x.nft\"\n"}}, nil, "services.ingest.nftables.files.observe: deploy/ingest.nft: holds an include or names the ruleset"},
		{"service nftables closing its table in a string", []edit{{"deploy/ingest.nft", "\t\tip saddr @trusted counter\n\t}\n}\n", "\t\tip saddr @probes counter comment \"{\"\n\t}\n}\ndelete table inet atlas\ntable inet ingest { comment \"}\" }\n"}}, nil, "services.ingest.nftables.files.observe: deploy/ingest.nft: holds something after its table"},
		{"service nftables after its table", []edit{{"deploy/ingest.nft", "\t\tip saddr @trusted counter\n\t}\n}\n", "\t\tip saddr @trusted counter\n\t}\n}\ntable ip x {}\n"}}, nil, "services.ingest.nftables.files.observe: deploy/ingest.nft: holds something after its table"},
		{"service nftables unbalanced", []edit{{"deploy/ingest.nft", "\t\tip saddr @trusted counter\n\t}\n}\n", "\t\tip saddr @probes counter\n\t}\n"}}, nil, "services.ingest.nftables.files.observe: deploy/ingest.nft: its braces do not balance"},
		{"service nftables missing", []edit{{sp, "nftables: deploy/vpn.nft", "nftables: deploy/none.nft"}}, nil, "services.vpn.nftables: open "},
		{"service nftables of one file beyond its table", []edit{{"deploy/vpn.nft", "table inet vpn {", "table inet other {"}}, nil, `services.vpn.nftables: deploy/vpn.nft: does not start with "table inet vpn {"`},
		{"a picked table's file missing", []edit{{sp, "enforce: deploy/ingest-enforce.nft", "enforce: deploy/none.nft"}}, nil, "services.ingest.nftables.files.enforce: open "},
		{"a picked table's value", []edit{{sp, "enforce: deploy/ingest-enforce.nft", "-enforce: deploy/ingest-enforce.nft"}}, nil, "services.ingest.nftables.files.-enforce: not a value naming a table's file"},
		{"a picked table's sets", []edit{{"deploy/ingest-enforce.nft", "	set trusted {", "	set allowed {"}}, nil, "services.ingest.nftables.files: its files declare different sets (enforce: [allowed probes], observe: [probes trusted])"},
		{"a picked table's input of a set", []edit{{sp, "input: INGEST_POSTURE,", "input: TRUSTED_PROBES,"}}, nil, "services.ingest.nftables.input: TRUSTED_PROBES is also services.ingest.sets.trusted's: an input picking a table picks it alone"},
		{"a picked table's input of a forward_auth", []edit{{sp, "input: INGEST_POSTURE,", "input: AUTH_URI,"}}, nil, "services.ingest.nftables.input: AUTH_URI is also front.routes["},
		{"a picked table's input of a service's address", []edit{{sp, "input: INGEST_POSTURE,", "input: RELAY_ADDRESS,"}}, nil, "services.ingest.nftables.input: RELAY_ADDRESS is also services.relay.address_input"},
		{"a picked table's input of an L4 route", []edit{{sp, "input: INGEST_POSTURE,", "input: ECHO_SOURCES,"}}, nil, "services.ingest.nftables.input: ECHO_SOURCES is also l4.routes["},
		{"a picked table's input of an extension", []edit{{sp, "input: INGEST_POSTURE,", "input: SEARCH_URL,"}}, nil, "services.ingest.nftables.input: SEARCH_URL is also extensions[0]'s"},
		{"a picked table's advanced input", []edit{{sp, `default: observe, shapes: [docker, kairos] }`, `advanced: true, shapes: [docker, kairos] }`}}, nil, "services.ingest.nftables.input: INGEST_POSTURE is advanced, never asked nor recorded"},
		{"a picked table's input with a profile", []edit{{sp, `default: observe, shapes: [docker, kairos] }`, `default: observe, profile: probes, shapes: [docker, kairos] }`}}, nil, "services.ingest.nftables.input: INGEST_POSTURE is asked only with the profile probes: the table loads on every install"},
		{"a picked table's input", []edit{{sp, "input: INGEST_POSTURE,", "input: NO_SUCH,"}}, nil, "services.ingest.nftables.input: NO_SUCH is not an input"},
		{"a picked table's secret input", []edit{{sp, `default: observe, shapes: [docker, kairos] }`, `default: observe, secret: true, shapes: [docker, kairos] }`}}, nil, "services.ingest.nftables.input: INGEST_POSTURE is secret"},
		{"a picked table's input in one mode", []edit{{sp, `default: observe, shapes: [docker, kairos] }`, `default: observe, when: tls, shapes: [docker, kairos] }`}}, nil, "services.ingest.nftables.input: INGEST_POSTURE is asked only when tls"},
		{"a picked table's input on one shape", []edit{{sp, `default: observe, shapes: [docker, kairos] }`, `default: observe, shapes: [docker] }`}}, nil, "services.ingest.nftables.input: INGEST_POSTURE must be asked on every shape"},
		{"a picked table's default", []edit{{sp, `default: observe, shapes: [docker, kairos] }`, `default: count, shapes: [docker, kairos] }`}}, nil, `services.ingest.nftables.input: INGEST_POSTURE's default "count" picks no table (one of enforce, observe)`},
		{"a picked table's input without a value", []edit{{sp, `default: observe, shapes: [docker, kairos] }`, `shapes: [docker, kairos] }`}}, nil, "services.ingest.nftables.input: INGEST_POSTURE has no default and is not required: an empty value picks no table (one of enforce, observe)"},
		{"a picked table without files", []edit{{sp, "files: { observe: deploy/ingest.nft, enforce: deploy/ingest-enforce.nft } }", "files: {} }"}}, nil, "a table an input picks names its input and a file by each of its values"},
		{"a picked table's unknown key", []edit{{sp, "{ input: INGEST_POSTURE,", "{ inputs: INGEST_POSTURE,"}}, nil, "field inputs not found in a table an input picks (input, files)"},
		{"service interface without its input", []edit{{sp, "{ interface: edge, address_input: RELAY_ADDRESS }", "{ interface: edge }"}}, nil, "services.relay: interface and address_input go together"},
		{"service interface not a NIC", []edit{{sp, "{ interface: edge, address_input: RELAY_ADDRESS }", "{ interface: vpn0, address_input: RELAY_ADDRESS }"}}, nil, `services.relay.interface: "vpn0" is not a NIC of host.interfaces`},
		{"service address input unknown", []edit{{sp, "address_input: RELAY_ADDRESS }", "address_input: NOPE }"}}, nil, "services.relay.address_input: NOPE is not an input"},
		{"service address default", []edit{{sp, `prompt: "Address the relay has of its own on the edge network (empty: none)", optional: true,`, `prompt: "Address the relay has of its own on the edge network (empty: none)", default: nowhere,`}}, nil, `services.relay.address_input: RELAY_ADDRESS's default "nowhere" is not an address`},
		{"service on the host's network with an address", []edit{{"deploy/compose.yaml", "    profiles: [relay]\n", "    profiles: [relay]\n    network_mode: host\n"}}, nil, "services.relay.interface: relay runs with network_mode host"},
		{"update order", []edit{{sp, "update: start-first,", "update: rolling,"}}, nil, `services.api.update: "rolling": stop-first (the default) or start-first`},
		{"update socket without start-first", []edit{{sp, "update: start-first, update_signal: SIGUSR2, update_socket:", "update_socket:"}}, nil, "services.api.update_socket: is the directory a start-first overlap hands its sockets over in"},
		{"update socket relative", []edit{{sp, "update_socket: /run/atlas/handoff", "update_socket: run/atlas"}}, nil, `services.api.update_socket: "run/atlas": a directory of the container`},
		{"update socket /", []edit{{sp, "update_socket: /run/atlas/handoff", "update_socket: /"}}, nil, `services.api.update_socket: "/": a directory of the container`},
		{"update signal without start-first", []edit{{sp, "update: start-first, update_signal: SIGUSR2", "update_signal: SIGUSR2"}}, nil, "services.api.update_signal: is what a start-first overlap sends the old container"},
		{"update signal unknown", []edit{{sp, "update_signal: SIGUSR2", "update_signal: SIGKILL"}}, nil, `services.api.update_signal: "SIGKILL": one of SIGHUP, SIGINT, SIGQUIT, SIGTERM, SIGUSR1, SIGUSR2, SIGWINCH`},
		{"update ready without start-first", []edit{{sp, "update: start-first, update_signal: SIGUSR2, update_socket: /run/atlas/handoff, update_ready: ready, update_decline_status: 75", "update_ready: ready"}}, nil, "services.api.update_ready: is the file a start-first overlap's new container writes once ready: set update: start-first"},
		{"update decline without start-first", []edit{{sp, "update: start-first, update_signal: SIGUSR2, update_socket: /run/atlas/handoff, update_ready: ready, update_decline_status: 75", "update_decline_status: 75"}}, nil, "services.api.update_decline_status: is how a start-first overlap's new container declines it: set update: start-first"},
		{"update ready a path", []edit{{sp, "update_ready: ready", "update_ready: a/ready"}}, nil, `services.api.update_ready: "a/ready": a file name of update_socket's directory, without a /`},
		{"update ready ..", []edit{{sp, "update_ready: ready", "update_ready: .."}}, nil, `services.api.update_ready: "..": a file name`},
		{"update ready without its socket", []edit{{sp, "update_socket: /run/atlas/handoff, ", ""}}, nil, "services.api.update_ready: is a file of update_socket's directory: set update_socket"},
		{"update ready without its signal", []edit{{sp, "update_signal: SIGUSR2, ", ""}}, nil, "services.api.update_ready: holds update_signal until the new container writes it: set update_signal"},
		{"update decline status -1", []edit{{sp, "update_decline_status: 75", "update_decline_status: -1"}}, nil, "services.api.update_decline_status: -1: an exit status from 1 to 124"},
		{"update decline status 0", []edit{{sp, "update_decline_status: 75", "update_decline_status: 0"}}, nil, "services.api.update_decline_status: 0: an exit status from 1 to 124"},
		{"front hosts unknown", []edit{{sp, "front_hosts: host-gateway", "front_hosts: public"}}, nil, `services.vpn.front_hosts: "public": loopback (the default), host-gateway or none`},
		{"front hosts off the host's network", []edit{{sp, "api: { memory: { percent: 10, min: 256M },", "api: { front_hosts: none, memory: { percent: 10, min: 256M },"}}, nil, "services.api.front_hosts: is where a service on the host's network reaches the front's domains: api is not on it"},
		{"update decline status 125", []edit{{sp, "update_decline_status: 75", "update_decline_status: 125"}}, nil, "services.api.update_decline_status: 125: an exit status from 1 to 124"},
		{"start-first with an address", []edit{{sp, "address_input: RELAY_ADDRESS }", "address_input: RELAY_ADDRESS, update: start-first }"}}, nil, "services.relay.update: relay has an address of its own"},
		{"start-first with a container name", []edit{{cp, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    container_name: atlas-api\n    image: ${STOWAGE_IMAGE_API}\n"}}, nil, "services.api.update: api sets container_name atlas-api"},
		{"start-first with replicas", []edit{{cp, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    deploy: { replicas: 2 }\n    image: ${STOWAGE_IMAGE_API}\n"}}, nil, "services.api.update: api runs 2 containers"},
		{"start-first publishing a port", []edit{{cp, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    ports: [\"127.0.0.1:9090:9090\"]\n    image: ${STOWAGE_IMAGE_API}\n"}}, nil, "services.api.update: api publishes ports from its own network"},
		{"start-first without its healthcheck", []edit{{cp, "    healthcheck:\n      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n      interval: 2s\n      retries: 30\n", "    healthcheck: { disable: true }\n"}}, nil, "services.api.update: api disables its healthcheck"},
		{"start-first with replicas from a variable", []edit{{cp, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    deploy: { replicas: \"${API_REPLICAS}\" }\n    image: ${STOWAGE_IMAGE_API}\n"}}, nil, `services.api.update: api's number of containers is "${API_REPLICAS}", which only a run knows`},
		{"start-first with a NONE healthcheck", []edit{{cp, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: [\"NONE\"]\n"}}, nil, "services.api.update: api disables its healthcheck"},
		{"start-first with a namespace sidecar", []edit{{cp, "    profiles: [relay]\n", "    profiles: [relay]\n    network_mode: service:api\n"}}, nil, "services.api.update: relay joins api's namespace (network_mode: service:api)"},
		{"start-first with a pid sidecar", []edit{{cp, "    profiles: [relay]\n", "    profiles: [relay]\n    pid: service:api\n"}}, nil, "services.api.update: relay joins api's namespace (pid: service:api)"},
		{"start-first with an ipc sidecar", []edit{{cp, "    profiles: [relay]\n", "    profiles: [relay]\n    ipc: service:api\n"}}, nil, "services.api.update: relay joins api's namespace (ipc: service:api)"},
		{"start-first lending its volumes", []edit{{cp, "    profiles: [relay]\n", "    profiles: [relay]\n    volumes_from: [\"api:ro\"]\n"}}, nil, "services.api.update: relay mounts api's volumes (volumes_from: api:ro)"},
		{"start-first in another's namespace", []edit{{cp, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    network_mode: service:ui\n    image: ${STOWAGE_IMAGE_API}\n"}}, nil, "services.api.update: api runs in another's network namespace (network_mode service:ui)"},
		{"start-first lending its volumes through extends", []edit{{cp, "    profiles: [relay]\n", "    profiles: [relay]\n    extends: ui\n"}, {cp, "  ui:\n    image: ${STOWAGE_IMAGE_UI}\n", "  ui:\n    volumes_from: [api]\n    image: ${STOWAGE_IMAGE_UI}\n"}}, nil, "services.api.update: relay mounts api's volumes (volumes_from: api)"},
		{"start-first with a disabled base healthcheck", []edit{{cp, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    extends: ui\n    image: ${STOWAGE_IMAGE_API}\n"}, {cp, "      test: [\"CMD\", \"wget\", \"-q\", \"-O\", \"/dev/null\", \"http://127.0.0.1:8080/\"]\n", "      disable: true\n"}}, nil, "services.api.update: api disables its healthcheck"},
		{"start-first with a test of no probe", []edit{{cp, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: [\"curl\", \"-f\", \"http://localhost:9090\"]\n"}}, nil, "services.api.update: api's healthcheck test starts with curl, not CMD, CMD-SHELL or NONE"},
		{"start-first with a test of no command", []edit{{cp, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: [\"CMD-SHELL\", \"\"]\n"}}, nil, "services.api.update: api's healthcheck test runs no command"},
		{"start-first with a blank string test", []edit{{cp, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: \" \"\n"}}, nil, "api's healthcheck test runs no command"},
		{"start-first with an empty string test", []edit{{cp, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: \"\"\n"}}, nil, "api's healthcheck test runs no command"},
		{"start-first with CMD alone", []edit{{cp, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: [\"CMD\"]\n"}}, nil, "api's healthcheck test runs no command"},
		{"start-first with a blank CMD-SHELL and args", []edit{{cp, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: [\"CMD-SHELL\", \"\", \"probe\"]\n"}}, nil, "api's healthcheck test runs no command"},
		{"start-first with a blank CMD and args", []edit{{cp, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: [\"CMD\", \" \", \"probe\"]\n"}}, nil, "api's healthcheck test runs no command"},
		{"start-first with a NONE string", []edit{{cp, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: NONE\n"}}, nil, "api's healthcheck test is the string NONE"},
		{"start-first with a command not a string", []edit{{cp, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: [\"CMD\", 1]\n"}}, nil, "api's healthcheck test has a command (after CMD) that is not a string"},
		{"start-first with disable as a string", []edit{{cp, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n      disable: \"true\"\n"}}, nil, "services.api.update: api disables its healthcheck"},
		{"start-first with disable: yes", []edit{{cp, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n      disable: yes\n"}}, nil, "services.api.update: api disables its healthcheck"},
		{"start-first with a fixed address", []edit{{cp, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    networks: { default: { ipv4_address: 172.30.0.5 } }\n    image: ${STOWAGE_IMAGE_API}\n"}}, nil, "services.api.update: api sets networks.default.ipv4_address"},
		{"start-first with a fixed MAC", []edit{{cp, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    mac_address: 02:42:ac:11:00:02\n    image: ${STOWAGE_IMAGE_API}\n"}}, nil, "services.api.update: api sets mac_address"},
		{"start-first with a broken test from a variable", []edit{{cp, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: [\"curl\", \"-f\", \"http://localhost:${API_PORT:-9090}\"]\n"}}, nil, "api's healthcheck test starts with curl"},
		{"start-first inheriting a fixed address", []edit{{cp, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    extends: ui\n    image: ${STOWAGE_IMAGE_API}\n"}, {cp, "  ui:\n    image: ${STOWAGE_IMAGE_UI}\n", "  ui:\n    mac_address: 02:42:ac:11:00:02\n    image: ${STOWAGE_IMAGE_UI}\n"}}, nil, "services.api.update: api sets mac_address"},
		{"start-first inheriting a base network's address", []edit{{cp, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    extends: ui\n    networks: { default: { aliases: [atlas-api] } }\n    image: ${STOWAGE_IMAGE_API}\n"}, {cp, "  ui:\n    image: ${STOWAGE_IMAGE_UI}\n", "  ui:\n    networks: { default: { ipv4_address: 172.30.0.5 } }\n    image: ${STOWAGE_IMAGE_UI}\n"}}, nil, "services.api.update: api sets networks.default.ipv4_address"},
		{"L4 upstream inheriting networks", []edit{{cp, "  echo:\n", "  echo:\n    extends: ui\n"}, {cp, "  ui:\n    image: ${STOWAGE_IMAGE_UI}\n", "  ui:\n    networks: [default]\n    image: ${STOWAGE_IMAGE_UI}\n"}}, nil, "deploy/compose.yaml: services.ui.networks: echo extends ui, whose networks it takes"},
		{"start-first linked to", []edit{{cp, "    profiles: [relay]\n", "    profiles: [relay]\n    links: [\"api:www\"]\n"}}, nil, "services.api.update: relay links to api (links: api:www)"},
		{"links entry not a string", []edit{{cp, "    profiles: [relay]\n", "    profiles: [relay]\n    links: [api, 123]\n"}}, nil, "deploy/compose.yaml: services.relay.links[1]: 123 is not a string, which Compose refuses"},
		{"volumes_from not a list", []edit{{cp, "    profiles: [relay]\n", "    profiles: [relay]\n    volumes_from: api\n"}}, nil, "deploy/compose.yaml: services.relay.volumes_from: is not a list"},
		{"start-first linked to through extends", []edit{{cp, "    profiles: [relay]\n", "    profiles: [relay]\n    extends: ui\n"}, {cp, "  ui:\n    image: ${STOWAGE_IMAGE_UI}\n", "  ui:\n    links: [api]\n    image: ${STOWAGE_IMAGE_UI}\n"}}, nil, "services.api.update: relay links to api (links: api)"},
		{"start-first inheriting a container name", []edit{{cp, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    extends: ui\n    image: ${STOWAGE_IMAGE_API}\n"}, {cp, "  ui:\n    image: ${STOWAGE_IMAGE_UI}\n", "  ui:\n    container_name: atlas-ui\n    image: ${STOWAGE_IMAGE_UI}\n"}}, nil, "services.api.update: api sets container_name atlas-ui"},
		{"firmware without a reason", []edit{{sp, "reason: \"the E810's DDP package: without it ice runs in safe mode, one queue a port\"", "reason: \"\""}}, nil, "host.firmware.intel/ice/ddp/ice.pkg.reason: is required"},
		{"package key unknown", []edit{{sp, "tcpdump: { reason:", "tcpdump: { version: \"4\", reason:"}}, nil, "field version not found"},
		{"kernel arg of Kairos's own", []edit{{sp, "    iommu: { value: pt,", "    rd.shell: { value: \"1\","}}, nil, "host.kernel_args.rd.shell: is Kairos's own (rd)"},
		{"kernel arg name", []edit{{sp, "    iommu: { value: pt,", "    \"io mmu\": { value: pt,"}}, nil, "host.kernel_args.io mmu: not a kernel argument's name"},
		{"kernel arg value", []edit{{sp, "    iommu: { value: pt,", "    iommu: { value: \"pt\\\"\","}}, nil, "host.kernel_args.iommu.value: \"pt\\\"\": letters"},
		{"kernel arg marks a fallback", []edit{{sp, "    iommu: { value: pt,", "    iommu: { value: \"pt,upgrade_failure\","}}, nil, `host.kernel_args.iommu.value: "pt,upgrade_failure" holds upgrade_failure`},
		{"kernel arg spelt with _", []edit{{sp, "    iommu: { value: pt,", "    net.naming_scheme: { value: v238,"}}, nil, "host.kernel_args.net.naming_scheme: is Kairos's own (net.naming-scheme)"},
		{"kernel arg without a reason", []edit{{sp, "reason: \"the NICs' DMA passed through, not translated\"", "reason: \"\""}}, nil, "host.kernel_args.iommu.reason: is required"},
		{"sysctl of a profile", []edit{{sp, "    vm.swappiness: {", "    net.netfilter.nf_conntrack_max: {"}}, nil, "host.sysctls.net.netfilter.nf_conntrack_max: is a tune profile's"},
		{"sysctl key", []edit{{sp, "    vm.swappiness: {", "    vm/swappiness: {"}}, nil, "host.sysctls.vm/swappiness: not a kernel setting's key"},
		{"sysctl value", []edit{{sp, "vm.swappiness: { value: \"10\"", "vm.swappiness: { value: \"10;reboot\""}}, nil, `host.sysctls.vm.swappiness.value: "10;reboot"`},
		{"a NIC's ARP setting below all's", []edit{{sp, `    vm.swappiness: { value: "10",`, `    net.ipv4.conf.edge.arp_announce: { value: "1", reason: "r" }
    vm.swappiness: { value: "10",`}}, nil, "host.sysctls.net.ipv4.conf.edge.arp_announce.value: 1 is below the arp_announce 2 all holds on a VM of several NIC roles, and the kernel takes the larger: set net.ipv4.conf.all.arp_announce to 1"},
		{"default's ARP setting below all's", []edit{{sp, `    vm.swappiness: { value: "10",`, `    net.ipv4.conf.default.arp_ignore: { value: "0", reason: "r" }
    vm.swappiness: { value: "10",`}}, nil, "host.sysctls.net.ipv4.conf.default.arp_ignore.value: 0 is below the arp_ignore 1 all holds"},
		{"all's ARP announce out of range", []edit{{sp, `    vm.swappiness: { value: "10",`, `    net.ipv4.conf.all.arp_announce: { value: "5", reason: "r" }
    vm.swappiness: { value: "10",`}}, nil, "host.sysctls.net.ipv4.conf.all.arp_announce.value: 5: arp_announce is 0, 1 or 2"},
		{"a NIC's ARP ignore out of range", []edit{{sp, `    vm.swappiness: { value: "10",`, `    net.ipv4.conf.edge.arp_ignore: { value: "4", reason: "r" }
    vm.swappiness: { value: "10",`}}, nil, "host.sysctls.net.ipv4.conf.edge.arp_ignore.value: 4: arp_ignore is 0, 1, 2, 3 or 8"},
		{"a NIC's ARP setting below the project's all", []edit{{sp, `    vm.swappiness: { value: "10",`, `    net.ipv4.conf.all.arp_ignore: { value: "2", reason: "r" }
    net.ipv4.conf.edge.arp_ignore: { value: "1", reason: "r" }
    vm.swappiness: { value: "10",`}}, nil, "host.sysctls.net.ipv4.conf.edge.arp_ignore.value: 1 is below the arp_ignore 2 all holds"},
		{"sysctl without a reason", []edit{{sp, "reason: \"postgres's pages stay in RAM\"", "reason: \"\""}}, nil, "host.sysctls.vm.swappiness.reason: is required"},
		{"power", []edit{{sp, "  power: performance", "  power: turbo"}}, nil, `host.power: "turbo": performance or platform`},
		{"module key unknown", []edit{{sp, "pcspkr: { block: true,", "pcspkr: { blocked: true,"}}, nil, "field blocked not found"},
		{"health gate", []edit{{sp, "poll_s: 30 }", "poll_s: 900 }"}}, nil, "poll_s < deadline_s"},
		{"lock not semver", nil, map[string]string{"stowage.lock": "stowage: one\n"}, "stowage: version \"one\" is not MAJOR.MINOR.PATCH"},
		{"lock unknown key", nil, map[string]string{"stowage.lock": "stowage: 1.0.0\nruntimes: {}\n"}, "runtimes"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := testutil.CopyExample(t, "full")
			for _, e := range c.edits {
				if e.file == "audit-allow.yaml" {
					// The fixture alone: live entries change as upstream fixes land.
					testutil.Write(t, root, e.file, testutil.Allowance)
				}
				testutil.Edit(t, root, e.file, e.old, e.new)
			}
			for f, content := range c.write {
				testutil.Write(t, root, f, content)
			}
			res, err := Run(root, filepath.Join(root, specFile), now)
			var errs []string
			if err != nil {
				errs = []string{err.Error()} // strict decoding refuses before any rule runs
			} else {
				errs = errorsOf(res)
			}
			for _, e := range errs {
				if strings.Contains(e, c.want) {
					return
				}
			}
			t.Fatalf("no error containing %q; got:\n%s", c.want, strings.Join(errs, "\n"))
		})
	}
}

// A key the provision hook returns is judged per shape: one an input asks on Kubernetes alone is
// the hook's on Docker and the VM; one every shape records (here an input of Docker and the VM the
// chart's ConfigMap also sets, under a template's condition) is refused, naming each.
func TestHookReturnsAreJudgedPerShape(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "returns: [ADMIN_API_KEY, ADMIN_LOGIN]", "returns: [ADMIN_API_KEY, DATABASE_URL, ECHO_ADDRESS]")
	errs := strings.Join(errorsOf(run(t, root)), "\n")
	if strings.Contains(errs, "hooks.provision.returns") {
		t.Fatalf("refused: %s", errs)
	}
	testutil.Edit(t, root, provisionEnv, "  API_URL:", "  {{- if .Values.echo }}\n  ECHO_ADDRESS: {{ .Values.echo | quote }}\n  {{- end }}\n  API_URL:")
	errs = strings.Join(errorsOf(run(t, root)), "\n")
	want := "hooks.provision.returns[2]: ECHO_ADDRESS is an input on docker, a key of the chart's ConfigMap <release>-stowage-provision on kubernetes, an input on kairos"
	if !strings.Contains(errs, want) || strings.Contains(errs, "DATABASE_URL is") {
		t.Fatalf("no error containing %q; got:\n%s", want, errs)
	}
}

// An L4 allowlist input wrong in several ways is refused for each: one fix never hides the next.
func TestAnAllowlistInputsErrorsAreEachReported(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, `default: "0.0.0.0/0 ::/0", shapes: [docker, kairos] }`, `default: "0.0.0.0/0 ::/0", shapes: [kairos], secret: true, advanced: true, when: tls }`)
	errs := strings.Join(errorsOf(run(t, root)), "\n")
	for _, want := range []string{
		"l4.routes[1].allow_input: ECHO_SOURCES must be asked on the docker and kairos shapes",
		"l4.routes[1].allow_input: ECHO_SOURCES is secret: the firewall's rules show it",
		"l4.routes[1].allow_input: ECHO_SOURCES is advanced, never asked",
		"l4.routes[1].allow_input: ECHO_SOURCES is asked only when tls",
	} {
		if !strings.Contains(errs, want) {
			t.Errorf("no error containing %q; got:\n%s", want, errs)
		}
	}
}

// A NIC's ARP setting at or above all's holds (the kernel takes the larger), all's being the
// project's own where it sets it: none is refused.
func TestANICsARPSettingAtAllsHolds(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, `    vm.swappiness: { value: "10",`, `    net.ipv4.conf.edge.arp_announce: { value: "2", reason: "r" }
    net.ipv4.conf.edge.arp_ignore: { value: "2", reason: "r" }
    net.ipv4.conf.all.arp_ignore: { value: "0", reason: "r" }
    net.ipv4.conf.default.arp_ignore: { value: "0", reason: "r" }
    vm.swappiness: { value: "10",`)
	res, err := Run(root, filepath.Join(root, specFile), now)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range errorsOf(res) {
		if strings.Contains(e, "arp_") {
			t.Errorf("%s", e)
		}
	}
}

// Rules of a project without a database or a front: what only a database or a front needs is
// refused where it is declared. examples/stateless being clean is the positive control.
func TestEachRuleFiresOnStateless(t *testing.T) {
	for _, c := range []struct{ name, old, new, want string }{
		{"backup", "provider: volumes-age-rclone, volumes: [state]", "provider: pg-age-rclone, profiles: { full: all }", "backup: a pg-age-rclone backup backs a database up, and the project declares none (volumes-age-rclone backs up the volumes of a project without one)"},
		{"command backup", "provider: volumes-age-rclone, volumes: [state]", "provider: command, image: server, cmd: [x]", "backup: a command backup backs a database up, and the project declares none"},
		{"unknown backup", "provider: volumes-age-rclone, volumes: [state]", "provider: restic", `backup: unknown provider "restic" (pg-age-rclone, volumes-age-rclone, command)`},
		{"backup without volumes", "provider: volumes-age-rclone, volumes: [state]", "provider: volumes-age-rclone", "backup: volumes-age-rclone: volumes is required"},
		{"backup of a volume undeclared", "volumes: [state] }", "volumes: [gone] }", `backup.volumes[0]: "gone" is not a volume deploy/compose.yaml declares`},
		{"data reset", "    state: { uid: 1000 }", "    state: { uid: 1000 }\n  reset: [state]", "data.reset: reset-db resets a database, and the project declares none"},
		{"postgres modes", "kubernetes: { chart: deploy/chart }", "kubernetes: { chart: deploy/chart, postgres_modes: [external] }", "shapes.kubernetes.postgres_modes: the database's modes, and the project declares no database"},
		// Without a front there is no TLS mode to ask an input in.
		{"when without a front", `default: "hello" }`, `default: "hello", when: tls }`, `inputs[0].when: "tls": the project has no front, so no TLS mode: the input would never be asked`},
		// A front section with anything in it is a front, linted as one.
		{"partial front", "\nhealth:\n", "\nfront: { http_port: 8080 }\n\nhealth:\n", "front.tls_modes: at least one TLS mode is required"},
		{"endpoint without a front", "\nshapes:\n", "\nendpoint: lookup\n\nshapes:\n", `endpoint: "lookup" is not a route of front.routes`},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := testutil.CopyExample(t, "stateless")
			testutil.Edit(t, root, specFile, c.old, c.new)
			errs := strings.Join(errorsOf(run(t, root)), "\n")
			if !strings.Contains(errs, c.want) {
				t.Fatalf("no %q in:\n%s", c.want, errs)
			}
		})
	}
	// Without a front no TLS mode is recorded for the stack to read.
	root := testutil.CopyExample(t, "stateless")
	testutil.Edit(t, root, "deploy/compose.yaml", "      - state:/state\n", "      - state:/state\n    environment: { MODE: \"${STOWAGE_TLS_MODE}\" }\n")
	if errs := strings.Join(errorsOf(run(t, root)), "\n"); !strings.Contains(errs, "STOWAGE_TLS_MODE: the project has no front, so no TLS mode is recorded") {
		t.Errorf("STOWAGE_TLS_MODE without a front: %s", errs)
	}
}

// A uid's range is checked on both sides: 0 and the largest user Linux gives are accepted.
func TestVolumeUIDBounds(t *testing.T) {
	t.Parallel()
	for _, uid := range []string{"0", "4294967294"} {
		root := testutil.CopyExample(t, "stateless")
		testutil.Edit(t, root, specFile, "state: { uid: 1000 }", "state: { uid: "+uid+" }")
		if errs := errorsOf(run(t, root)); len(errs) > 0 {
			t.Errorf("uid %s: %v", uid, errs)
		}
	}
}

// A front terminating TLS for L4 routes alone needs no HTTP route and no portal; without an L4
// route with tls, an empty front.routes is refused, and a front with routes needs a portal naming one.
func TestFrontOfL4TLSRoutesAlone(t *testing.T) {
	t.Parallel()
	const front = "\nfront:\n  tls_modes: [internal, byo, acme, dns-cloudflare]\n  publish_ca: { volume: state }\n\nhealth:\n"
	const route = "{ name: lookup, protocol: tcp, port: 8090, upstream: server:8080 }"
	const tlsRoute = "{ name: lookup, protocol: tcp, port: 8090, upstream: server:8080, tls: { domain_input: LOOKUP_DOMAIN } }"
	for _, c := range []struct {
		name, route, portal string
		want                []string
	}{
		{"l4 tls alone", tlsRoute, "", nil},
		{"portal naming no route", tlsRoute, "  portal: lookup\n", []string{`front.portal: "lookup" names no route`}},
		{"no l4 tls", route, "", []string{"front.routes: at least one route is required", `front.portal: "" names no route`}},
		// A front with HTTP routes keeps its portal, L4 routes with tls or not.
		{"no portal beside routes", tlsRoute, "  routes: [{ name: web, domain_input: WEB_DOMAIN, upstream: server:8080 }]\n", []string{`front.portal: "" names no route`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := testutil.CopyExample(t, "stateless")
			testutil.Edit(t, root, specFile, route, c.route)
			testutil.Edit(t, root, specFile, "\nhealth:\n", strings.Replace(front, "\n\nhealth:", "\n"+c.portal+"\nhealth:", 1))
			errs := strings.Join(errorsOf(run(t, root)), "\n")
			if c.want == nil && errs != "" {
				t.Fatalf("want no error, got:\n%s", errs)
			}
			for _, w := range c.want {
				if !strings.Contains(errs, w) {
					t.Errorf("no %q in:\n%s", w, errs)
				}
			}
		})
	}
}

// Declared ALPN protocols an upstream speaks are accepted: the longest ID and a mix of words.
func TestL4TLSALPNAccepted(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "tls: { domain_input: ECHO_DOMAIN }", "tls: { domain_input: ECHO_DOMAIN, alpn: [echo/1, x-"+strings.Repeat("a", 253)+"] }")
	if errs := errorsOf(run(t, root)); len(errs) > 0 {
		t.Fatalf("%v", errs)
	}
	testutil.Edit(t, root, specFile, "x-"+strings.Repeat("a", 253), "x-"+strings.Repeat("a", 254))
	if errs := strings.Join(errorsOf(run(t, root)), "\n"); !strings.Contains(errs, "is not an ALPN protocol") {
		t.Fatalf("256 characters accepted: %s", errs)
	}
}

// Rules about an emptied section, set through the parsed spec so no other text is disturbed.
func TestEmptySections(t *testing.T) {
	cases := []struct {
		path  []string
		value any
		want  string
	}{
		{[]string{"images"}, map[string]any{}, "at least one image"},
		// full has an L4 route with tls, so no route is refused for the portal it names alone
		// (TestFrontOfL4TLSRoutesAlone has the refusal of no route).
		{[]string{"front", "routes"}, []any{}, `front.portal: "console" names no route`},
		{[]string{"shapes"}, map[string]any{}, "at least one deploy shape"},
	}
	for _, c := range cases {
		t.Run(strings.Join(c.path, "."), func(t *testing.T) {
			root := testutil.CopyExample(t, "full")
			testutil.SetYAML(t, root, specFile, c.path, c.value)
			errs := strings.Join(errorsOf(run(t, root)), "\n")
			if !strings.Contains(errs, c.want) {
				t.Fatalf("no %q in:\n%s", c.want, errs)
			}
		})
	}
}

// An interfaced route's upstream on the host's network is published by no Docker translation: its
// networks are not the holds' to judge.
func TestAHeldUpstreamOnTheHostsNetworkIsNotJudged(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "  echo: { cpus: 1, irq: on } ", "  echo: { cpus: 1, irq: on, host_network: true } ")
	testutil.Edit(t, root, composeFile, "      ECHO_ENDPOINT: ${STOWAGE_L4_ECHO}\n", "      ECHO_ENDPOINT: ${STOWAGE_L4_ECHO}\n    networks: [lan]\n")
	testutil.Edit(t, root, composeFile, "volumes:\n  postgres: {}\n", "networks:\n  lan: { driver: macvlan }\nvolumes:\n  postgres: {}\n")
	errs := strings.Join(errorsOf(run(t, root)), "\n")
	if strings.Contains(errs, "networks.lan is of the macvlan driver") {
		t.Fatalf("judged:\n%s", errs)
	}
	// The control: off the host's network, it is judged.
	testutil.Edit(t, root, specFile, "  echo: { cpus: 1, irq: on, host_network: true } ", "  echo: { cpus: 1, irq: on } ")
	if errs := strings.Join(errorsOf(run(t, root)), "\n"); !strings.Contains(errs, "networks.lan is of the macvlan driver, and echo is on it") {
		t.Fatalf("not judged:\n%s", errs)
	}
}

// The revision-suffix rule is reached through the version: a SemVer pre-release spelled like a
// revision cannot ship, its neighbour can.
func TestRevisionLikeVersionRefused(t *testing.T) {
	root := testutil.CopyExample(t, "minimal")
	testutil.Write(t, root, "VERSION", "1.1.0-r2\n")
	testutil.Write(t, root, "changes/1.1.0-r2.md", "- x\n")
	found := errorsOf(run(t, root))
	if len(found) != 1 || !strings.Contains(found[0], "version.scheme") || !strings.Contains(found[0], "ends like a revision suffix") {
		t.Fatalf("want one version.scheme error, got:\n%s", strings.Join(found, "\n"))
	}
	testutil.Write(t, root, "VERSION", "1.1.0-rc2\n")
	testutil.Write(t, root, "changes/1.1.0-rc2.md", "- x\n")
	if errs := errorsOf(run(t, root)); len(errs) > 0 {
		t.Fatalf("1.1.0-rc2 refused:\n%s", strings.Join(errs, "\n"))
	}
}

// Findings come out in the same order on every run.
func TestFindingsAreDeterministic(t *testing.T) {
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "{ console: 3000, api: 9090, ingest: 8080, ops: 9091, status: 9092, account: 9093 }", "{ console: 0, api: 70000, ingest: 99999, ops: 9091, a: 1, b: 2 }")
	first := run(t, root).Findings
	for range 20 {
		again := run(t, root).Findings
		for i := range first {
			if first[i] != again[i] {
				t.Fatalf("finding %d differs: %v vs %v", i, first[i], again[i])
			}
		}
	}
}

func TestMissingLock(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "minimal")
	if err := os.Remove(filepath.Join(root, "stowage.lock")); err != nil {
		t.Fatal(err)
	}
	res := run(t, root)
	found := false
	for _, f := range res.Findings {
		if f.Severity == Error && f.Where == "stowage.lock" && strings.Contains(f.Message, "run stowage lock") {
			found = true
		}
	}
	if !found {
		t.Error("missing lock not an error")
	}
	// A lock that does not load is reported once under its name, not prefixed twice.
	testutil.Write(t, root, "stowage.lock", "stowage: one\n")
	found = false
	for _, f := range run(t, root).Findings {
		if f.Severity == Error && f.Where == "stowage.lock" {
			found = strings.HasPrefix(f.Message, "stowage: version")
			if !found {
				t.Errorf("lock load error: %s", f)
			}
		}
	}
	if !found {
		t.Error("a lock that does not load is not reported")
	}
	// A valid lock silences it.
	testutil.Write(t, root, "stowage.lock", "stowage: 0.2.0\n")
	for _, f := range run(t, root).Findings {
		if strings.Contains(f.Where, "stowage.lock") {
			t.Errorf("valid lock still reported: %s", f)
		}
	}
}

func TestStrictSpecDecoding(t *testing.T) {
	root := testutil.CopyExample(t, "minimal")
	testutil.Edit(t, root, specFile, "\nname: notes\n", "\nname: notes\nnmae: typo\n")
	if _, err := Run(root, filepath.Join(root, specFile), now); err == nil || !strings.Contains(err.Error(), "nmae") {
		t.Fatalf("unknown key accepted: %v", err)
	}
	testutil.Edit(t, root, specFile, "apiVersion: stowage/v1", "apiVersion: stowage/v2")
	if _, err := Run(root, filepath.Join(root, specFile), now); err == nil || !strings.Contains(err.Error(), "upgrade stowage") {
		t.Fatalf("future apiVersion accepted: %v", err)
	}
}

func TestComposeVarParsing(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	content := "services:\n  a:\n    image: ${STOWAGE_IMAGE_A}\n    command: echo $$HOME $PLAIN ${D:-x} # ${COMMENTED}\n    entrypoint: |\n      # ${IN_BLOCK}\n      run\n"
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := ParseCompose(p)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]VarRef{}
	for _, v := range c.Vars {
		got[v.Name] = v
	}
	if _, ok := got["HOME"]; ok {
		t.Error("$$ escape read as a variable")
	}
	if _, ok := got["COMMENTED"]; ok {
		t.Error("a YAML comment was read")
	}
	if v, ok := got["IN_BLOCK"]; !ok || v.Line != 5 {
		t.Errorf("a '#' line inside a block scalar is compose text: %+v", v)
	}
	if v := got["PLAIN"]; v.HasDefault || v.Line != 4 {
		t.Errorf("PLAIN = %+v", v)
	}
	if v := got["D"]; !v.HasDefault || v.Default != "x" || v.Op != ":-" {
		t.Errorf("D = %+v", v)
	}
}

// A port bound to a loopback address stays on this host; any other is published past it.
func TestPublishesBeyondLoopback(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		ports any
		want  bool
	}{
		{nil, false}, {[]any{}, false},
		{[]any{"127.0.0.1:6060:6060"}, false}, {[]any{"[::1]:6060:6060/udp"}, false}, {[]any{"::1:6060:6060"}, false},
		{[]any{"${STOWAGE_LOOPBACK_ADDRESS}:5432:5432"}, false}, {[]any{map[string]any{"target": 80, "host_ip": "127.0.0.2"}}, false},
		{[]any{"127.0.0.1:${PG_PORT:-5432}:5432"}, false}, {[]any{"${STOWAGE_LOOPBACK_ADDRESS}:${P:-1}:1"}, false},
		{[]any{"[127.0.0.1]:6060"}, true}, {[]any{"[127.0.0.1]:"}, true}, {[]any{"${HOST:-127.0.0.1}:1:1"}, true},
		{[]any{"$STOWAGE_LOOPBACK_ADDRESS:1:1"}, false}, {[]any{"${STOWAGE_LOOPBACK_ADDRESS:-127.0.0.1}:1:1"}, false},
		{[]any{"${STOWAGE_LOOPBACK_ADDRESS:+0.0.0.0}:1:1"}, true}, {[]any{"${STOWAGE_LOOPBACK_ADDRESSES}:1:1"}, true},
		{[]any{"6060:6060"}, true}, {[]any{"6060"}, true}, {[]any{6060}, true}, {[]any{"0.0.0.0:6060:6060"}, true},
		{[]any{"127.0.0.1:1:1", "192.0.2.1:2:2"}, true}, {[]any{map[string]any{"target": 80}}, true}, {"6060:6060", true},
	} {
		if got := PublishesBeyondLoopback(c.ports); got != c.want {
			t.Errorf("%v: %v", c.ports, got)
		}
	}
}

func FuzzPublishesBeyondLoopback(f *testing.F) {
	for _, s := range []string{"127.0.0.1:1:1", "[::1]:1:1", "[", "::1:1:1", "${STOWAGE_LOOPBACK_ADDRESS}:1:1", "1"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		// An entry kept on this host names its host before two port fields.
		if !PublishesBeyondLoopback([]any{p}) && strings.Count(p, ":") < 2 {
			t.Fatalf("%q counted as loopback", p)
		}
	})
}

func TestImageVar(t *testing.T) {
	if got := ImageVar("admin-api"); got != "STOWAGE_IMAGE_ADMIN_API" {
		t.Errorf("ImageVar = %s", got)
	}
}

func TestInterpolations(t *testing.T) {
	cases := []struct {
		in   string
		want []string // Name/Op/Default triples, flattened
	}{
		{"plain", nil},
		{"$$HOME and $$", nil},
		{"$A-b", []string{"A", "", ""}},
		{"${A}", []string{"A", "", ""}},
		{"${A:-x}${B-y}", []string{"A", ":-", "x", "B", "-", "y"}},
		{"${A:-${B:-z}}", []string{"A", ":-", "${B:-z}", "B", ":-", "z"}},
		{"${A:?need ${B}}", []string{"A", ":?", "need ${B}", "B", "", ""}},
		{"${A:-$$}", []string{"A", ":-", "$$"}},
		{"$1 and $", nil},
	}
	for _, c := range cases {
		refs, err := Interpolations(c.in)
		if err != nil {
			t.Errorf("%q: %v", c.in, err)
			continue
		}
		var got []string
		for _, r := range refs {
			got = append(got, r.Name, r.Op, r.Default)
		}
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("%q: got %q, want %q", c.in, got, c.want)
		}
	}
	for _, bad := range []string{"${A", "${}", "${1A}", "${A!x}", "${A:-${B}"} {
		if _, err := Interpolations(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Properties: parsing never panics, every reference names a valid variable, and a value with no
// '$' has no reference.
// Expand gives what compose gives, and refuses what it refuses.
func TestExpand(t *testing.T) {
	t.Parallel()
	get := func(k string) (string, bool) {
		v, ok := map[string]string{"A": "a", "E": "", "B_1": "b"}[k]
		return v, ok
	}
	for in, want := range map[string]string{
		"": "", "x": "x", "$A": "a", "$B_1-x": "b-x", "${A}/${B_1}": "a/b", "$$A": "$A", "$${A}": "${A}", "${U}": "", "$U.": ".",
		"${A:-x}": "a", "${E:-x}": "x", "${E-x}": "", "${U-x}": "x", "${U:-${A}_${U-y}}": "a_y",
		"${A:+x}": "x", "${E:+x}": "", "${E+x}": "x", "${U+x}": "", "${A:?no}": "a", "${E?no}": "",
	} {
		if got, err := Expand(in, get); err != nil || got != want {
			t.Errorf("%q: %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"${E:?no}", "${U?no}", "${U:?}", "${", "${A", "${}", "${1}", "${A!x}", "$", "a$ b", "$1", "${U:-${U:?}}"} {
		if got, err := Expand(in, get); err == nil {
			t.Errorf("%q: %q, not refused", in, got)
		}
	}
}

func FuzzInterpolations(f *testing.F) {
	for _, s := range []string{"${A:-${B}}", "$$A", "${A", "x $B y", "${A:?${B:+${C}}}"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		refs, err := Interpolations(s)
		if err != nil {
			return
		}
		if !strings.Contains(s, "$") && len(refs) > 0 {
			t.Fatalf("%q: references without a dollar", s)
		}
		for _, r := range refs {
			if r.Name == "" || !isNameStart(r.Name[0]) {
				t.Fatalf("%q: bad name %q", s, r.Name)
			}
		}
	})
}

// `${X:+v}` and `${X+v}` are defined when X is unset: they need no declaration (positive control
// for the required-variable rule).
func TestAlternateValueNeedsNoDeclaration(t *testing.T) {
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "${LOG_LEVEL:-info}", "info${DEBUG:+-debug}${TRACE+-trace}")
	if errs := errorsOf(run(t, root)); len(errs) > 0 {
		t.Fatalf("errors:\n%s", strings.Join(errs, "\n"))
	}
}

func TestGitInBuildContext(t *testing.T) {
	root := testutil.CopyExample(t, "full")
	testutil.Write(t, root, ".git/HEAD", "ref: refs/heads/main\n")
	errs := strings.Join(errorsOf(run(t, root)), "\n")
	for _, img := range []string{"images.api.context", "images.ingest.context"} {
		if !strings.Contains(errs, img+": .git: ") {
			t.Errorf("no .git error for %s:\n%s", img, errs)
		}
	}
	if strings.Contains(errs, "images.ui.context") {
		t.Error("ui's context (ui/) holds no .git")
	}
	testutil.Write(t, root, ".dockerignore", ".git\n")
	if errs := errorsOf(run(t, root)); len(errs) > 0 {
		t.Fatalf("excluded .git still reported:\n%s", strings.Join(errs, "\n"))
	}
}

// A named context is read through no link (the digest would never see the files BuildKit sends);
// a stage may start FROM one; one shadowing a stage, or read by no step, is warned.
func TestNamedBuildContextRules(t *testing.T) {
	warned := func(res *Result, msg string) bool {
		return slices.ContainsFunc(res.Findings, func(f Finding) bool { return f.Severity == Warning && strings.Contains(f.String(), msg) })
	}
	t.Run("symlink", func(t *testing.T) {
		root := testutil.CopyExample(t, "full")
		if err := os.Symlink("migrations", filepath.Join(root, "linked")); err != nil {
			t.Fatal(err)
		}
		testutil.Edit(t, root, specFile, "contexts: { schema: migrations }", "contexts: { schema: linked }")
		if errs := strings.Join(errorsOf(run(t, root)), "\n"); !strings.Contains(errs, "images.api.contexts.schema: linked goes through a symbolic link") {
			t.Errorf("a linked context is not refused:\n%s", errs)
		}
	})
	t.Run("symlink above", func(t *testing.T) {
		// A link at a parent component, out of the project: the path's last component is a
		// real directory, and still the context is not a directory of the project.
		root := testutil.CopyExample(t, "full")
		outside := t.TempDir()
		testutil.Write(t, outside, "lib/a", "a\n")
		if err := os.Symlink(outside, filepath.Join(root, "third_party")); err != nil {
			t.Fatal(err)
		}
		testutil.Edit(t, root, specFile, "contexts: { schema: migrations }", "contexts: { schema: migrations, ext: third_party/lib }")
		if errs := strings.Join(errorsOf(run(t, root)), "\n"); !strings.Contains(errs, "images.api.contexts.ext: third_party/lib goes through a symbolic link") {
			t.Errorf("a context under a linked parent is not refused:\n%s", errs)
		}
	})
	t.Run("a flagged, normalised FROM of a context", func(t *testing.T) {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, "contexts: { schema: migrations }", "contexts: { schema: migrations, base: server }")
		testutil.Edit(t, root, "docker/api.Dockerfile", "FROM python:3.13-alpine@sha256:8451adc2cf05f2fb0c76ef80e3a9f9b6866b1d20137f6d39e9dc955c41cb7f56 AS build", "FROM --platform=linux/amd64 docker.io/base:latest AS build")
		if errs := errorsOf(run(t, root)); len(errs) > 0 {
			t.Errorf("FROM docker.io/base:latest of the context base is refused:\n%s", strings.Join(errs, "\n"))
		}
	})
	t.Run("a replaced stage's base is never pulled", func(t *testing.T) {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, "contexts: { schema: migrations }", "contexts: { schema: migrations, build: server }")
		testutil.Edit(t, root, "docker/api.Dockerfile", "FROM python:3.13-alpine@sha256:8451adc2cf05f2fb0c76ef80e3a9f9b6866b1d20137f6d39e9dc955c41cb7f56 AS build", "FROM python:3.13-alpine AS build")
		if errs := strings.Join(errorsOf(run(t, root)), "\n"); strings.Contains(errs, "FROM python:3.13-alpine must be pinned") {
			t.Errorf("the base of a stage a named context replaces is held to pinning:\n%s", errs)
		}
	})
	t.Run("a linked main context", func(t *testing.T) {
		root := testutil.CopyExample(t, "full")
		if err := os.Symlink("ui", filepath.Join(root, "ui-link")); err != nil {
			t.Fatal(err)
		}
		testutil.Edit(t, root, specFile, "ui:        { context: ui, dockerfile: ui/Dockerfile }", "ui:        { context: ui-link, dockerfile: ui/Dockerfile }")
		if errs := strings.Join(errorsOf(run(t, root)), "\n"); !strings.Contains(errs, "images.ui.context: ui-link goes through a symbolic link") {
			t.Errorf("a linked main context is not refused:\n%s", errs)
		}
	})
	t.Run("from a context", func(t *testing.T) {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, "docker/api.Dockerfile", "FROM python:3.13-alpine@sha256:8451adc2cf05f2fb0c76ef80e3a9f9b6866b1d20137f6d39e9dc955c41cb7f56 AS build", "FROM schema AS build")
		res := run(t, root)
		if errs := errorsOf(res); len(errs) > 0 {
			t.Errorf("FROM a named context is refused as an unpinned base:\n%s", strings.Join(errs, "\n"))
		}
		// The control: the same FROM of a name that is no context is still an unpinned base.
		testutil.Edit(t, root, "docker/api.Dockerfile", "FROM schema AS build", "FROM schemas AS build")
		if errs := strings.Join(errorsOf(run(t, root)), "\n"); !strings.Contains(errs, "FROM schemas must be pinned by digest") {
			t.Errorf("an unknown FROM is not refused:\n%s", errs)
		}
	})
	t.Run("shadows a stage", func(t *testing.T) {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, "contexts: { schema: migrations }", "contexts: { schema: migrations, build: server }")
		if res := run(t, root); !warned(res, "the named context build replaces the stage of that name") {
			t.Error("a context shadowing a stage is not warned")
		}
		if res := run(t, testutil.CopyExample(t, "full")); warned(res, "replaces the stage") {
			t.Error("the example's own context is warned as shadowing a stage (control)")
		}
	})
}

// A named build context is held to its OWN .dockerignore, the one BuildKit applies to it: the
// main context's ignore file does not reach it, and its own excluding .git makes it clean.
func TestGitInNamedBuildContext(t *testing.T) {
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "contexts: { schema: migrations }", "contexts: { schema: migrations, vendored: vendored }")
	testutil.Write(t, root, "vendored/.git", "gitdir: ../.git/modules/vendored\n")
	testutil.Write(t, root, "vendored/src/a", "a\n")
	// The main context's ignore file excludes it, and still it is reported: not its rules.
	testutil.Write(t, root, ".dockerignore", "vendored/.git\n")
	if errs := strings.Join(errorsOf(run(t, root)), "\n"); !strings.Contains(errs, "images.api.contexts.vendored: vendored/.git: ") {
		t.Errorf("no .git error for the named context:\n%s", errs)
	}
	testutil.Write(t, root, "vendored/.dockerignore", ".git\n")
	if errs := errorsOf(run(t, root)); len(errs) > 0 {
		t.Fatalf("a named context excluding its .git is still refused:\n%s", strings.Join(errs, "\n"))
	}
}

// A scheme that cannot answer is reported once, against the scheme.
func TestFailingSchemeReportedOnce(t *testing.T) {
	root := testutil.CopyExample(t, "minimal")
	if err := testutil.WriteExecutable(filepath.Join(root, "scheme.sh"), []byte("#!/bin/sh\nexit 1\n")); err != nil {
		t.Fatal(err)
	}
	testutil.Edit(t, root, specFile, "scheme: { provider: semver }", "scheme: { provider: command, cmd: [./scheme.sh] }")
	found := errorsOf(run(t, root))
	if len(found) != 1 || !strings.Contains(found[0], "version.scheme") {
		t.Fatalf("want one version.scheme error, got:\n%s", strings.Join(found, "\n"))
	}
}

// nextKey is the next top-level or shapes key of a spec: where a shape's block ends.
var nextKey = regexp.MustCompile(`\n(  )?[a-z]`)

// A start-first service without a healthcheck of its compose file is warned (the image's own is
// what the overlap waits for), as is one an L4 route targets with the Docker shape (its port is
// published there, so it is replaced stop-first) and with the kairos shape (both containers
// listen on its port there); the example's api warns of none.
func TestStartFirstWarnings(t *testing.T) {
	t.Parallel()
	warned := func(res *Result, msg string) bool {
		for _, f := range res.Findings {
			if f.Severity == Warning && strings.Contains(f.Message, msg) {
				return true
			}
		}
		return false
	}
	const health, l4 = "api sets no healthcheck", "echo is l4.routes[0]'s upstream: on Docker"
	root := testutil.CopyExample(t, "full")
	if res := run(t, root); warned(res, health) || warned(res, "upstream: on Docker") {
		t.Fatalf("the example warns: %+v", res.Findings)
	}
	testutil.Edit(t, root, composeFile, "    healthcheck:\n      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n      interval: 2s\n      retries: 30\n", "")
	testutil.Edit(t, root, specFile, "echo: { cpus: 1, irq: on }", "echo: { cpus: 1, irq: on, update: start-first }")
	if res := run(t, root); !warned(res, health) || !warned(res, l4) || !warned(res, "echo is l4.routes[0]'s upstream: on the VM it runs on the host's network") {
		t.Fatalf("findings: %+v", res.Findings)
	}
	testutil.Edit(t, root, composeFile, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"8080\"]\n", "")
	testutil.Edit(t, root, specFile, "ingest: { nftables: {", "ingest: { update: start-first, nftables: {")
	if res := run(t, root); !warned(res, "ingest's healthcheck sets no test") {
		t.Fatalf("findings: %+v", res.Findings)
	}
	// A healthcheck merges key by key through extends: the base's test with the service's interval.
	testutil.Edit(t, root, composeFile, "  ingest:\n", "  ingest:\n    extends: relay\n")
	if res := run(t, root); warned(res, "ingest's healthcheck sets no test") || warned(res, "ingest sets no healthcheck") {
		t.Fatalf("an inherited test: %+v", res.Findings)
	}
	// The service's own test and disable win over its base's.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    extends: ui\n    image: ${STOWAGE_IMAGE_API}\n")
	testutil.Edit(t, root, composeFile, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n      disable: false\n")
	testutil.Edit(t, root, composeFile, "  ui:\n    image: ${STOWAGE_IMAGE_UI}\n", "  ui:\n    healthcheck: { test: [\"NONE\"], disable: true }\n    image: ${STOWAGE_IMAGE_UI}\n")
	if res := run(t, root); slices.ContainsFunc(res.Findings, func(f Finding) bool { return strings.Contains(f.Message, "api disables its healthcheck") }) {
		t.Fatalf("its own healthcheck: %+v", res.Findings)
	}
	// On the host's network without update_socket, both containers listen on its ports.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, ", update_socket: /run/atlas/handoff, update_ready: ready, update_decline_status: 75 }", " }")
	testutil.Edit(t, root, composeFile, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    network_mode: host\n    image: ${STOWAGE_IMAGE_API}\n")
	if res := run(t, root); !warned(res, "api runs on the host's network, where both containers of an overlap listen on its ports") ||
		!warned(res, "api runs on the host's network, where every container of the stack reaches its port 9090 directly") {
		t.Fatalf("host network: %+v", res.Findings)
	}
	// With update_socket it is the app's handoff: no warning.
	testutil.Edit(t, root, specFile, "update_signal: SIGUSR2 }", "update_signal: SIGUSR2, update_socket: /run/atlas/handoff }")
	if res := run(t, root); warned(res, "api runs on the host's network, where both containers") {
		t.Fatalf("host network with update_socket: %+v", res.Findings)
	}
	// An L4 upstream: on the VM, warned without update_socket alone; on Docker, warned unless on
	// the host's network.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "echo: { cpus: 1, irq: on }", "echo: { cpus: 1, irq: on, update: start-first, update_socket: /run/echo }")
	if res := run(t, root); warned(res, "echo is l4.routes[0]'s upstream: on the VM") || !warned(res, l4) {
		t.Fatalf("an L4 upstream with update_socket: %+v", res.Findings)
	}
	testutil.Edit(t, root, composeFile, "    command: [atlas-server, echo, \"17007\", \"17009\"]\n", "    command: [atlas-server, echo, \"17007\", \"17009\"]\n    network_mode: host\n")
	if res := run(t, root); warned(res, l4) {
		t.Fatalf("an L4 upstream on the host's network: %+v", res.Findings)
	}
	// Each L4 warning is its shape's: without the kairos shape no VM warning, without the docker
	// shape no Docker one.
	for _, c := range []struct{ shape, gone, kept string }{
		{"kairos", "echo is l4.routes[0]'s upstream: on the VM", l4},
		{"docker", l4, "echo is l4.routes[0]'s upstream: on the VM"},
	} {
		root = testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, "echo: { cpus: 1, irq: on }", "echo: { cpus: 1, irq: on, update: start-first }")
		raw, err := os.ReadFile(filepath.Join(root, specFile))
		if err != nil {
			t.Fatal(err)
		}
		y := string(raw)
		start := strings.Index(y, "\n  "+c.shape+":")
		if start < 0 {
			t.Fatalf("the example has no %s shape", c.shape)
		}
		end := len(y)
		if next := nextKey.FindStringIndex(y[start+1:]); next != nil {
			end = start + 1 + next[0]
		}
		testutil.Write(t, root, specFile, y[:start]+y[end:])
		if res := run(t, root); warned(res, c.gone) || !warned(res, c.kept) {
			t.Fatalf("without the %s shape: %+v", c.shape, res.Findings)
		}
	}
	// disable as a string that casts to false leaves the healthcheck on.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n      disable: \"off\"\n")
	if res := run(t, root); slices.ContainsFunc(res.Findings, func(f Finding) bool { return strings.Contains(f.Message, "api disables its healthcheck") }) {
		t.Fatalf("disable: off: %+v", res.Findings)
	}
	// disable that Compose does not read as a boolean is warned; a $$ escape is no variable.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: [\"CMD-SHELL\", \"atlas-server probe $$((9000 + 90))\"]\n")
	if res := run(t, root); warned(res, "api's healthcheck test comes from a variable") {
		t.Fatalf("an escaped $: %+v", res.Findings)
	}
	testutil.Edit(t, root, composeFile, "$$((9000 + 90))\"]\n", "$$((9000 + 90))\"]\n      disable: \"1\"\n")
	if res := run(t, root); !warned(res, "api's healthcheck disable is 1, which only a run knows or Compose does not read as a boolean") {
		t.Fatalf("disable 1: %+v", res.Findings)
	}
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n      disable: ${HC_OFF:-false}\n")
	if res := run(t, root); !warned(res, "api's healthcheck disable is ${HC_OFF:-false}, which only a run knows") {
		t.Fatalf("disable from a variable: %+v", res.Findings)
	}
	// A test whose head comes from a variable is warned, not refused; with a disable from a
	// variable, both are warned.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: [\"${HC_KIND:-CMD}\", \"atlas-server\", \"probe\", \"9090\"]\n      disable: ${HC_OFF:-false}\n")
	if res := run(t, root); !warned(res, "api's healthcheck test comes from a variable") || !warned(res, "api's healthcheck disable is ${HC_OFF:-false}") ||
		slices.ContainsFunc(res.Findings, func(f Finding) bool { return f.Severity == Error && strings.Contains(f.Message, "api's healthcheck") }) {
		t.Fatalf("a head from a variable: %+v", res.Findings)
	}
	// A service joining a container by name may be joining the start-first service's: warned.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "    profiles: [relay]\n", "    profiles: [relay]\n    ipc: container:atlas-api-1\n")
	testutil.Edit(t, root, composeFile, "    ipc: container:atlas-api-1\n", "    ipc: container:atlas-api-1\n    volumes_from: [\"container:atlas-api-1:ro\", \"container:atlas-api-2\"]\n")
	res := run(t, root)
	n := 0
	for _, f := range res.Findings {
		if strings.Contains(f.Message, "joins a container by its name or ID") {
			n++
		}
	}
	if !warned(res, "joins a container by its name or ID (container:atlas-api-1)") || !warned(res, "joins a container by its name or ID (container:atlas-api-1:ro)") || n != 2 {
		t.Fatalf("a container joined by name: %+v", res.Findings)
	}
	// One from a variable is warned too; a start-first service's own network_mode is an error alone.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "    profiles: [relay]\n", "    profiles: [relay]\n    ipc: ${RELAY_IPC:-service:api}\n")
	testutil.Edit(t, root, composeFile, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    network_mode: container:vpn\n    image: ${STOWAGE_IMAGE_API}\n")
	res = run(t, root)
	if !warned(res, "${RELAY_IPC:-service:api}, which only a run resolves") || warned(res, "(container:vpn)") ||
		!slices.ContainsFunc(res.Findings, func(f Finding) bool {
			return f.Severity == Error && strings.Contains(f.Message, "api runs in another's network namespace (network_mode container:vpn)")
		}) {
		t.Fatalf("a join from a variable, the service's own: %+v", res.Findings)
	}
	// A start-first service's own network_mode from a variable is warned.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    network_mode: ${API_NET:-host}\n    ports: [\"127.0.0.1:9090:9090\"]\n    image: ${STOWAGE_IMAGE_API}\n")
	if res := run(t, root); !warned(res, "${API_NET:-host}, which only a run resolves: if it is service:… or container:…, or a network of its own while it publishes ports, the install replaces api stop-first") || warned(res, "api stop-first, and if it is host") ||
		slices.ContainsFunc(res.Findings, func(f Finding) bool {
			return f.Severity == Error && strings.Contains(f.Message, "api publishes ports from its own network")
		}) {
		t.Fatalf("its own network_mode from a variable: %+v", res.Findings)
	}
	// A start-first service named after a keyword is no volumes_from of a container.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "    profiles: [relay]\n", "    profiles: [relay]\n    volumes_from: [\"container:atlas-db-1\"]\n")
	testutil.Edit(t, root, specFile, "echo: { cpus: 1, irq: on }", "echo: { cpus: 1, irq: on, update: start-first }")
	if res := run(t, root); slices.ContainsFunc(res.Findings, func(f Finding) bool { return strings.Contains(f.Message, "mounts echo's volumes") }) {
		t.Fatalf("an unrelated container's volumes: %+v", res.Findings)
	}
	// external_links name a container: warned as one; an unbraced $VAR network_mode is a variable,
	// which spares an L4 upstream the Docker warning.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "    profiles: [relay]\n", "    profiles: [relay]\n    external_links: [\"atlas-api-1:api\"]\n")
	testutil.Edit(t, root, specFile, "echo: { cpus: 1, irq: on }", "echo: { cpus: 1, irq: on, update: start-first }")
	testutil.Edit(t, root, composeFile, "    command: [atlas-server, echo, \"17007\", \"17009\"]\n", "    command: [atlas-server, echo, \"17007\", \"17009\"]\n    network_mode: $ECHO_NET\n")
	res = run(t, root)
	if !warned(res, "links to a container by its name (atlas-api-1:api)") || !warned(res, "$ECHO_NET, which only a run resolves: if it is service:… or container:…, or a network of its own while it publishes ports (its L4 route's on Docker included), the install replaces echo stop-first") || warned(res, l4) {
		t.Fatalf("external_links, an unbraced variable: %+v", res.Findings)
	}
	// Without ports, its own network_mode from a variable names no ports case; service:${X} is the
	// refusal's alone.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    network_mode: ${API_NET:-bridge}\n    image: ${STOWAGE_IMAGE_API}\n")
	if res := run(t, root); !warned(res, "${API_NET:-bridge}, which only a run resolves") || warned(res, "while it publishes ports") {
		t.Fatalf("no ports: %+v", res.Findings)
	}
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    network_mode: service:${PEER:-ui}\n    image: ${STOWAGE_IMAGE_API}\n")
	if res := run(t, root); warned(res, "which only a run resolves") {
		t.Fatalf("service:${X}: %+v", res.Findings)
	}
	// links from a variable is warned; a non-string entry is no link (refused, not warned).
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "    profiles: [relay]\n", "    profiles: [relay]\n    links: [\"${PEER:-api}\"]\n    external_links: [123]\n")
	res = run(t, root)
	if !warned(res, "${PEER:-api}, which only a run resolves: if it names a start-first service, the install") || warned(res, "links to a container by its name") {
		t.Fatalf("links from a variable: %+v", res.Findings)
	}
	// A test from a variable is warned: lint cannot tell it runs a probe.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: [\"CMD-SHELL\", \"${API_PROBE:-atlas-server probe 9090}\"]\n")
	if res := run(t, root); !warned(res, "api's healthcheck test comes from a variable") {
		t.Fatalf("a test from a variable: %+v", res.Findings)
	}
	// An empty test is the image's.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "      test: [\"CMD\", \"atlas-server\", \"probe\", \"9090\"]\n", "      test: []\n")
	if res := run(t, root); !warned(res, "api's healthcheck sets no test") {
		t.Fatalf("an empty test: %+v", res.Findings)
	}
}

// update_decline_status is accepted from 1 to 124 (the example's 75 between), and warned with
// update_signal and no update_ready, where a decline after the signal fails the start.
func TestUpdateDeclineStatus(t *testing.T) {
	t.Parallel()
	const decline = "the overlap sends update_signal as soon as the new container runs"
	warned := func(res *Result, msg string) bool {
		return slices.ContainsFunc(res.Findings, func(f Finding) bool { return f.Severity == Warning && strings.Contains(f.Message, msg) })
	}
	for _, n := range []string{"1", "124"} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, "update_decline_status: 75", "update_decline_status: "+n)
		if res := run(t, root); res.Errors() != 0 || warned(res, decline) {
			t.Fatalf("%s: %+v", n, res.Findings)
		}
	}
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, ", update_ready: ready", "")
	if res := run(t, root); !warned(res, decline) {
		t.Fatalf("without update_ready: %+v", res.Findings)
	}
}

// An L4 route's upstream runs on the host's network on the VM: front_hosts is its to set.
func TestFrontHostsOfAnL4Upstream(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "echo: { cpus: 1, irq: on }", "echo: { cpus: 1, irq: on, front_hosts: none }")
	if res := run(t, root); res.Errors() != 0 {
		t.Fatalf("%+v", res.Findings)
	}
}

// An input counts as read when the provision hook's env or a handoff step's lists it, and only
// then: a hook no longer receives every input.
func TestInputOnlyTheHookReads(t *testing.T) {
	t.Parallel()
	warned := func(res *Result) bool {
		for _, f := range res.Findings {
			if f.Severity == Warning && strings.Contains(f.Message, "ADMIN_EMAIL is asked but read by no compose service and no hook") {
				return true
			}
		}
		return false
	}
	root := testutil.CopyExample(t, "full")
	res := run(t, root)
	if warned(res) {
		t.Fatal("warned while the hook's env lists it")
	}
	// An input asked on Kubernetes only is the chart's to read, never the compose file's.
	for _, f := range res.Findings {
		if strings.Contains(f.Message, "DATABASE_URL is asked") {
			t.Errorf("warned: %s", f.Message)
		}
	}
	testutil.Edit(t, root, specFile, "env: [ADMIN_EMAIL, ADMIN_PASSWORD,", "env: [ADMIN_PASSWORD,")
	if res := run(t, root); !warned(res) {
		t.Fatalf("findings: %+v", res.Findings)
	}
	// A handoff's step reads what its env lists, its check's too.
	testutil.Edit(t, root, specFile, "cmd: [handoff.py, check], env: []", "cmd: [handoff.py, check], env: [ADMIN_EMAIL]")
	if res := run(t, root); warned(res) {
		t.Fatal("warned while the handoff's check lists it")
	}
}

// An input a `command` provider's env lists is read, as the hook's: the schema-compat's and the
// health's, and nothing else reads it.
func TestInputOnlyACommandReads(t *testing.T) {
	t.Parallel()
	const unread = "PROBE_TOKEN is asked but read by no compose service and no hook"
	type edit struct{ file, old, new string }
	warned := func(res *Result) bool {
		for _, f := range res.Findings {
			if f.Severity == Warning && strings.Contains(f.Message, unread) {
				return true
			}
		}
		return false
	}
	input := []edit{{specFile, "  - { key: ADMIN_EMAIL,", "  - { key: PROBE_TOKEN, prompt: \"The probe's token\", required: true }\n  - { key: ADMIN_EMAIL,"}}
	schemaEnv := "    env: []                                                    # it reads"
	health := "  provider: http-status\n  service: api\n  port: 8000\n  path: /healthz/ready\n  expect: 200\n"
	backup := "  provider: pg-age-rclone\n  profiles: { full: all }\n  volumes: [uploads]"
	for name, c := range map[string]struct {
		edits []edit
		warn  bool
		errs  int // the backup command's: none runs on the kairos shape's VM
	}{
		"none":   {input, true, 0},
		"schema": {append(slices.Clone(input), edit{specFile, schemaEnv, "    env: [PROBE_TOKEN]                                         # it reads"}), false, 0},
		"health": {append(slices.Clone(input), edit{specFile, health, "  provider: command\n  image: api\n  cmd: [notes-api, ready]\n  env: [PROBE_TOKEN]\n"}), false, 0},
		// A backup command is validated, never run: its env reads nothing.
		"backup": {append(slices.Clone(input), edit{specFile, backup, "  provider: command\n  image: api\n  cmd: [notes-api, backup]\n  env: [PROBE_TOKEN]\n"}), true, 1},
	} {
		root := testutil.CopyExample(t, "minimal")
		for _, e := range c.edits {
			testutil.Edit(t, root, e.file, e.old, e.new)
		}
		if res := run(t, root); warned(res) != c.warn || res.Errors() != c.errs {
			t.Errorf("%s: warned %v, want %v: %+v", name, !c.warn, c.warn, res.Findings)
		}
	}
}

// A route's domain input declared under inputs (to give it a prompt) is read: the front reads it.
func TestDomainInputIsRead(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "minimal")
	testutil.Edit(t, root, specFile, "  - { key: ADMIN_EMAIL,", "  - { key: APP_DOMAIN, prompt: \"The app's domain\", required: true }\n  - { key: ADMIN_EMAIL,")
	for _, f := range run(t, root).Findings {
		t.Errorf("%s", f)
	}
}

// A service that takes its image from the service it extends is clean: compose inherits image:.
func TestExtendsInheritsTheImage(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "minimal")
	testutil.Edit(t, root, composeFile, "  web:\n    image: ${STOWAGE_IMAGE_WEB}\n", "  web:\n    extends: { service: api }\n    image: ${STOWAGE_IMAGE_WEB}\n  worker:\n    extends: api\n")
	for _, f := range run(t, root).Findings {
		t.Errorf("%s", f)
	}
}

// An extends error is its own service's: one extending it is not blamed, and a loop is reported
// once.
func TestExtendsErrorsOnce(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "minimal")
	testutil.Edit(t, root, composeFile, "  web:\n    image: ${STOWAGE_IMAGE_WEB}\n", "  web:\n    image: ${STOWAGE_IMAGE_WEB}\n  a:\n    image: ${STOWAGE_IMAGE_WEB}\n    extends: b\n  b:\n    image: ${STOWAGE_IMAGE_WEB}\n    extends: missing\n  x:\n    image: ${STOWAGE_IMAGE_WEB}\n    extends: y\n  y:\n    image: ${STOWAGE_IMAGE_WEB}\n    extends: x\n")
	var got []string
	for _, e := range errorsOf(run(t, root)) {
		if strings.Contains(e, ".extends") {
			got = append(got, e)
		}
	}
	want := []string{
		`error: deploy/compose.yaml: services.b.extends: extends "missing", which is not a service of this file`,
		"error: deploy/compose.yaml: services.x.extends: extends loops: x → y → x",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got:\n%s", strings.Join(got, "\n"))
	}
}

// The front's ports are TCP: an L4 route over UDP on 443 is clean, beside the front and acme.
// A kairos_init of another release than the bundle's boot assessment is derived from is warned
// before ship's build refuses it; the release itself is not.
func TestAnotherKairosInitReleaseIsWarned(t *testing.T) {
	t.Parallel()
	const tag = "kairos-init:" + kairos.KairosInitRelease + "@"
	root := testutil.CopyExample(t, "full")
	for _, f := range run(t, root).Findings {
		if strings.Contains(f.String(), "kairos_init") {
			t.Errorf("the release itself: %s", f)
		}
	}
	for _, other := range []string{"kairos-init:v4.3.0@", "kairos-init@"} {
		testutil.Edit(t, root, specFile, tag, other)
		res := run(t, root)
		if !slices.ContainsFunc(res.Findings, func(f Finding) bool {
			return f.Severity == Warning && strings.Contains(f.String(), "shapes.kairos.kairos_init:") && strings.Contains(f.String(), "takes kairos-init "+kairos.KairosInitRelease+" alone")
		}) {
			t.Errorf("%s: %+v", other, res.Findings)
		}
		testutil.Edit(t, root, specFile, other, tag)
	}
}

// A base whose repository is not ubuntu is warned before ship's build refuses it; Ubuntu itself,
// from a mirror included, is not.
func TestABaseOtherThanUbuntuIsWarned(t *testing.T) {
	t.Parallel()
	base := "base: " + strings.SplitAfter(testutil.KairosPin(t, filepath.Join(testutil.RepoRoot(t), "examples", "full"), "base"), "@")[0]
	warned := func(res *Result) bool {
		return slices.ContainsFunc(res.Findings, func(f Finding) bool {
			return f.Severity == Warning && strings.Contains(f.String(), "shapes.kairos.base:") && strings.Contains(f.String(), "takes Ubuntu alone")
		})
	}
	root := testutil.CopyExample(t, "full")
	for _, b := range []string{base, "base: localhost:5000/mirror/ubuntu:26.04@", "base: ubuntu@"} {
		testutil.Edit(t, root, specFile, base, b)
		if res := run(t, root); warned(res) {
			t.Errorf("%s: %+v", b, res.Findings)
		}
		testutil.Edit(t, root, specFile, b, base)
	}
	for _, b := range []string{"base: debian:13@", "base: localhost:5000/ubuntu-derived:1@"} {
		testutil.Edit(t, root, specFile, base, b)
		if res := run(t, root); !warned(res) {
			t.Errorf("%s: %+v", b, res.Findings)
		}
		testutil.Edit(t, root, specFile, b, base)
	}
}

// A host setting a network namespace keeps of its own is warned: the stack's containers miss it.
// One the namespace does not keep is not.
func TestAHostSettingOfTheNamespaceIsWarned(t *testing.T) {
	t.Parallel()
	warned := func(res *Result) bool {
		return slices.ContainsFunc(res.Findings, func(f Finding) bool {
			return f.Severity == Warning && strings.Contains(f.String(), "a namespace keeps its own")
		})
	}
	root := testutil.CopyExample(t, "full")
	if res := run(t, root); warned(res) {
		t.Errorf("vm.swappiness: %+v", res.Findings)
	}
	testutil.Edit(t, root, specFile, "    vm.swappiness: {", "    net.ipv4.tcp_keepalive_time: {")
	if res := run(t, root); !warned(res) || len(errorsOf(res)) > 0 {
		t.Errorf("net.ipv4.tcp_keepalive_time: %+v", res.Findings)
	}
	// Two keys are said once, with the services on the host's network the host's value holds for.
	testutil.Edit(t, root, specFile, "    net.ipv4.tcp_keepalive_time: {", "    net.ipv4.tcp_fin_timeout: { value: \"30\", reason: test }\n    net.ipv4.tcp_keepalive_time: {")
	res := run(t, root)
	var said []string
	for _, f := range res.Findings {
		if f.Severity == Warning && strings.Contains(f.String(), "a namespace keeps its own") {
			said = append(said, f.String())
		}
	}
	if len(said) != 1 || !strings.Contains(said[0], "host.sysctls: a namespace keeps its own net.ipv4.tcp_fin_timeout, net.ipv4.tcp_keepalive_time: ") ||
		!strings.Contains(said[0], "among it, vpn (on the host's network) and echo (on the VM's) included, for its network settings)") {
		t.Errorf("two keys: %q", said)
	}
	// An IPC key alone stays each container's, the host's network or not: none named.
	ipc := testutil.CopyExample(t, "full")
	testutil.Edit(t, ipc, specFile, "    vm.swappiness: {", "    kernel.shmmax: {")
	if res := run(t, ipc); !warned(res) || slices.ContainsFunc(res.Findings, func(f Finding) bool { return strings.Contains(f.String(), "included") }) {
		t.Errorf("kernel.shmmax: %+v", res.Findings)
	}
	// A compose service of network_mode host is on it too.
	testutil.Edit(t, root, composeFile, "  ui:\n    image: ${STOWAGE_IMAGE_UI}\n", "  ui:\n    network_mode: host\n    image: ${STOWAGE_IMAGE_UI}\n")
	if res := run(t, root); !slices.ContainsFunc(res.Findings, func(f Finding) bool {
		return strings.Contains(f.String(), "among it, ui, vpn (on the host's network) and echo (on the VM's) included, for its network settings)")
	}) {
		t.Errorf("network_mode host: %+v", res.Findings)
	}
	for key, want := range map[string]bool{"kernel.shmmax": true, "kernel.sem": true, "fs.mqueue.msg_max": true, "net.unix.max_dgram_qlen": true, "net.ipv4.tcp_mem": false, "net.core.rmem_default": false, "kernel.pid_max": false, "net.mptcp.enabled": true, "kernel.hostname": true, "kernel.sem_next_id": true,
		"net.ipv4.tcp_max_orphans": false, "net.ipv4.inet_peer_threshold": false, "net.ipv4.inet_peer_minttl": false, "net.ipv4.inet_peer_maxttl": false, "net.ipv4.fib_sync_mem": false, "net.netfilter.nf_conntrack_expect_max": false, "net.netfilter.nf_conntrack_buckets": false,
		"net.ipv4.tcp_max_syn_backlog": true, "net.ipv4.udp_rmem_min": true, "net.netfilter.nf_conntrack_tcp_timeout_established": true} {
		if namespaced(key) != want {
			t.Errorf("namespaced(%s) = %v", key, !want)
		}
	}
}

func TestRefTag(t *testing.T) {
	t.Parallel()
	for ref, want := range map[string]string{
		"quay.io/kairos/kairos-init:v4.4.0@sha256:ab": "v4.4.0",
		"localhost:5000/kairos-init@sha256:ab":        "",
		"localhost:5000/kairos-init:v1":               "v1",
		"kairos-init":                                 "",
	} {
		if got := refTag(ref); got != want {
			t.Errorf("%s: %q, want %q", ref, got, want)
		}
	}
}

// A login's password may be a secret input: one an operator gives.
func TestALoginFromASecretInput(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "basic_auth: { user: ops, secret: OPS_PASSWORD }", "basic_auth: { user: ops, secret: SEARCH_KEY }")
	if errs := errorsOf(run(t, root)); len(errs) > 0 {
		t.Fatal(strings.Join(errs, "\n"))
	}
}

// A project that does not offer none, the mode loopback serves, owes no loopback port.
func TestNoLoopbackPortsWithoutNone(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "tls_modes: [acme, dns-cloudflare, byo, internal, none]", "tls_modes: [acme, dns-cloudflare, byo, internal]")
	testutil.Edit(t, root, specFile, "  loopback_ports: { console: 3000, api: 9090, ingest: 8080, ops: 9091, status: 9092, account: 9093 }\n", "")
	testutil.Edit(t, root, specFile, "  loopback_env: { COOKIE_SECURE: \"false\", TRUSTED_PROXY_HOPS: \"0\" }\n", "")
	if errs := errorsOf(run(t, root)); len(errs) > 0 {
		t.Fatal(strings.Join(errs, "\n"))
	}
}

// https_port 80 is refused where a TLS front publishes it, and is nothing to a project offering
// loopback alone.
func TestHTTPSOn80OnlyWhereATLSFrontServes(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "minimal")
	testutil.Edit(t, root, specFile, "  loopback_ports:", "  https_port: 80\n  loopback_ports:")
	testutil.Edit(t, root, specFile, "tls_modes: [acme, byo, internal, none]", "tls_modes: [none]")
	if errs := errorsOf(run(t, root)); len(errs) > 0 {
		t.Fatal(strings.Join(errs, "\n"))
	}
}

// A service waiting for a one-shot to complete is warned unless Compose restarts it when a re-run
// makes the one-shot again (restart: true).
func TestAOneShotsReaderRestarts(t *testing.T) {
	t.Parallel()
	const without, unknown = "services.ingest.depends_on.echo-check: waits for the one-shot echo-check without restart: true",
		"services.ingest.depends_on.echo-check: restart: ${RESTART_DEPS:-true}, which only a run knows"
	for restart, warning := range map[string]string{"": without, ", restart: false": without, ", restart: true": "", `, restart: "${RESTART_DEPS:-true}"`: unknown} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, "deploy/compose.yaml", "      - spool:/var/spool/atlas\n", "      - spool:/var/spool/atlas\n    depends_on:\n      echo-check: { condition: service_completed_successfully"+restart+" }\n")
		res := run(t, root)
		got := slices.ContainsFunc(res.Findings, func(f Finding) bool { return f.Severity == Warning && strings.Contains(f.String(), warning) })
		if warning == "" && len(res.Findings) != 0 || warning != "" && (!got || len(res.Findings) != 1) {
			t.Errorf("%q: %+v", restart, res.Findings)
		}
	}
}

func TestL4UDPOnTheFrontsPort(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "protocol: udp, port: 17007, upstream: echo:17007", "protocol: udp, port: 443, upstream: echo:443")
	if errs := errorsOf(run(t, root)); len(errs) > 0 {
		t.Fatal(strings.Join(errs, "\n"))
	}
}

// A port the compose file publishes past Stowage is warned on the docker shape, whose host
// firewall is the operator's.
func TestPublishedPortOnDockerWarns(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "stateless")
	testutil.Edit(t, root, "deploy/compose.yaml", "    image: ${STOWAGE_IMAGE_SERVER}\n", "    image: ${STOWAGE_IMAGE_SERVER}\n    ports: [\"6060:6060\"]\n")
	res := run(t, root)
	if len(res.Findings) != 1 || res.Findings[0].Severity != Warning || !strings.Contains(res.Findings[0].String(), "ports: published past Stowage") {
		t.Fatalf("findings: %+v", res.Findings)
	}
}

// A service on the host's network with neither a docker nor a kairos shape is warned: only those
// run it there, the chart's pod sets hostNetwork itself.
func TestHostNetworkWithoutDockerNorKairosWarns(t *testing.T) {
	t.Parallel()
	const msg = "services.vpn.host_network: only the docker and kairos shapes run a service on the host's network"
	root := testutil.CopyExample(t, "full")
	if res := run(t, root); slices.ContainsFunc(res.Findings, func(f Finding) bool { return strings.Contains(f.String(), msg) }) {
		t.Fatalf("warned with both shapes: %+v", res.Findings)
	}
	raw, err := os.ReadFile(filepath.Join(root, specFile))
	if err != nil {
		t.Fatal(err)
	}
	y := string(raw)
	for _, shape := range []string{"docker", "kairos"} {
		start := strings.Index(y, "\n  "+shape+":")
		end := len(y)
		if next := nextKey.FindStringIndex(y[start+1:]); next != nil {
			end = start + 1 + next[0]
		}
		y = y[:start] + y[end:]
	}
	testutil.Write(t, root, specFile, y)
	res := run(t, root)
	if !slices.ContainsFunc(res.Findings, func(f Finding) bool { return f.Severity == Warning && strings.Contains(f.String(), msg) }) {
		t.Fatalf("not warned: %+v", res.Findings)
	}
	// Nor is an L4 route's allowlist enforced by Stowage on the cluster: the publisher lists it in
	// shapes.kubernetes.guarded (the chart or the operator enforces it), so nothing more is said;
	// the kubernetes shape's own warning covers it once it is not listed.
	if slices.ContainsFunc(res.Findings, func(f Finding) bool { return strings.Contains(f.String(), "l4.routes[1].allow_input") }) {
		t.Fatalf("the guarded allowlist warned: %+v", res.Findings)
	}
	testutil.Edit(t, root, specFile, "guarded: [api, ops, account, echo-udp]", "guarded: [api, ops]")
	if res := run(t, root); !slices.ContainsFunc(res.Findings, func(f Finding) bool {
		return f.Severity == Warning && strings.Contains(f.String(), "l4.routes[1].allow_input: echo-udp: on Kubernetes the chart publishes the route")
	}) {
		t.Fatalf("the allowlist not warned: %+v", res.Findings)
	}
	// A route to a host_network service held to interfaces: no Docker host to hold it, nothing said
	// of one.
	testutil.Edit(t, root, specFile, "upstream: echo:17007, allow_input: ECHO_SOURCES", "upstream: vpn:17007, allow_input: ECHO_SOURCES")
	if res := run(t, root); slices.ContainsFunc(res.Findings, func(f Finding) bool {
		return strings.Contains(f.String(), "a Docker host holds it in an nftables table")
	}) {
		t.Fatalf("a Docker host's hold without a docker shape: %+v", res.Findings)
	}
}

// An L4 route's allowlist to a service on the host's network is warned on the docker shape: Docker
// translates no port to it, and its sources are held on the host's input hook once the operator
// consents. One of a compose network_mode: host, which the installer does not run there itself, is
// held by nothing.
func TestL4AllowlistToTheHostsNetworkWarnsOnDocker(t *testing.T) {
	t.Parallel()
	const msg = "l4.routes[1].allow_input: on the docker shape vpn runs on the host's network, which Docker translates no port to: a Docker host holds the route's sources in an nftables table of the install's on its input hook once its operator consents (tune --apply)"
	root := testutil.CopyExample(t, "full")
	if res := run(t, root); slices.ContainsFunc(res.Findings, func(f Finding) bool { return strings.Contains(f.String(), "runs on the host's network") }) {
		t.Fatalf("warned of a bridged upstream: %+v", res.Findings)
	}
	testutil.Edit(t, root, specFile, "upstream: echo:17007, allow_input: ECHO_SOURCES", "upstream: vpn:17007, allow_input: ECHO_SOURCES")
	if res := run(t, root); !slices.ContainsFunc(res.Findings, func(f Finding) bool { return f.Severity == Warning && strings.Contains(f.String(), msg) }) {
		t.Fatalf("not warned: %+v", res.Findings)
	}
	// Its interfaces likewise, without a kairos shape: on the input hook.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "upstream: echo:17007, allow_input: ECHO_SOURCES", "upstream: vpn:17007, allow_input: ECHO_SOURCES")
	testutil.Edit(t, root, specFile, "  kairos:\n    base: "+testutil.KairosPin(t, root, "base")+"\n    kairos_init: "+testutil.KairosPin(t, root, "kairos_init")+"\n    disk_formats: [raw, qcow2, ova, vhd, gce, iso, netboot]\n    cloud_publish: [aws, azure, gcp]\n    disks: opt-in   # always: every ship publishes the disks; opt-in (the default): a ship asked to (--disks)\n    health_gate: { deadline_s: 600, deadline_after_reset_s: 1800, poll_s: 30 }\n    host_api: { api: [status, sets] }   # the api reads the VM's state and feeds ingest's sets through the host daemon, and nothing else; a list ([api]) gives every group\n    "+vmSizeLine+"   # vm create's least and default size\n", "")
	testutil.Write(t, root, "audit-allow.yaml", "")
	const ifaces = "l4.routes[1].interfaces: a Docker host holds it in an nftables table of the install's on its input hook (vpn runs on the host's network) once its operator consents (tune --apply)"
	if res := run(t, root); !slices.ContainsFunc(res.Findings, func(f Finding) bool { return f.Severity == Warning && strings.Contains(f.String(), ifaces) }) {
		t.Fatalf("interfaces not warned: %+v", res.Findings)
	}
	// A compose network_mode: host upstream (the VM refuses it, so no kairos shape).
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "  kairos:\n    base: "+testutil.KairosPin(t, root, "base")+"\n    kairos_init: "+testutil.KairosPin(t, root, "kairos_init")+"\n    disk_formats: [raw, qcow2, ova, vhd, gce, iso, netboot]\n    cloud_publish: [aws, azure, gcp]\n    disks: opt-in   # always: every ship publishes the disks; opt-in (the default): a ship asked to (--disks)\n    health_gate: { deadline_s: 600, deadline_after_reset_s: 1800, poll_s: 30 }\n    host_api: { api: [status, sets] }   # the api reads the VM's state and feeds ingest's sets through the host daemon, and nothing else; a list ([api]) gives every group\n    "+vmSizeLine+"   # vm create's least and default size\n", "")
	testutil.Write(t, root, "audit-allow.yaml", "")
	testutil.Edit(t, root, "deploy/compose.yaml", "    command: [atlas-server, echo, \"17007\", \"17009\"]\n", "    command: [atlas-server, echo, \"17007\", \"17009\"]\n    network_mode: host\n")
	const compose = "l4.routes[1].allow_input: on the docker shape echo runs on the host's network (its compose network_mode), whose input chain is the Docker host's operator's: the route is open to every source there"
	res := run(t, root)
	if !slices.ContainsFunc(res.Findings, func(f Finding) bool { return f.Severity == Warning && strings.Contains(f.String(), compose) }) {
		t.Fatalf("network_mode host not warned: %+v", res.Findings)
	}
	// Its interfaces likewise: nothing holds them, never DOCKER-USER.
	const composeIfaces = "l4.routes[1].interfaces: on Docker echo runs on the host's network by its compose network_mode, where nothing holds the route to its interfaces"
	if !slices.ContainsFunc(res.Findings, func(f Finding) bool { return f.Severity == Warning && strings.Contains(f.String(), composeIfaces) }) ||
		slices.ContainsFunc(res.Findings, func(f Finding) bool {
			return strings.Contains(f.String(), "l4.routes[1].interfaces: only the VM's firewall is Stowage's (a kairos shape): a Docker host holds it in DOCKER-USER")
		}) {
		t.Fatalf("network_mode host interfaces: %+v", res.Findings)
	}
	// With a kairos shape beside the docker one too (the VM refuses network_mode: host, an error;
	// the Docker host's warning stands).
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, "deploy/compose.yaml", "    command: [atlas-server, echo, \"17007\", \"17009\"]\n", "    command: [atlas-server, echo, \"17007\", \"17009\"]\n    network_mode: host\n")
	if res := run(t, root); !slices.ContainsFunc(res.Findings, func(f Finding) bool { return f.Severity == Warning && strings.Contains(f.String(), composeIfaces) }) {
		t.Fatalf("network_mode host interfaces with kairos: %+v", res.Findings)
	}
}

// An L4 route's allowlist on a kubernetes shape is the chart's or the cluster's to enforce: its
// input may be asked there, and the route is warned of unless the publisher lists it in
// shapes.kubernetes.guarded or unserved.
func TestL4AllowlistOnKubernetes(t *testing.T) {
	t.Parallel()
	const msg = "l4.routes[1].allow_input: echo-udp: on Kubernetes the chart publishes the route (stowage.l4), and Stowage enforces no source there"
	warned := func(res *Result) bool {
		return slices.ContainsFunc(res.Findings, func(f Finding) bool { return f.Severity == Warning && strings.Contains(f.String(), msg) })
	}
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, `default: "0.0.0.0/0 ::/0", shapes: [docker, kairos] }`, `default: "0.0.0.0/0 ::/0", shapes: [docker, kubernetes, kairos] }`)
	res := run(t, root)
	if errs := errorsOf(res); len(errs) > 0 || warned(res) {
		t.Fatalf("asked on kubernetes, guarded: %v %+v", errs, res.Findings)
	}
	testutil.Edit(t, root, specFile, "guarded: [api, ops, account, echo-udp]", "guarded: [api, ops]")
	if res := run(t, root); !warned(res) {
		t.Fatalf("not listed: %+v", res.Findings)
	}
	testutil.Edit(t, root, specFile, "unserved: [ingest]", "unserved: [ingest, echo-udp]")
	if res := run(t, root); warned(res) || len(errorsOf(res)) > 0 {
		t.Fatalf("unserved: %+v", res.Findings)
	}
	// A chart that publishes no L4 route says so, and warns of no allowlist.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "guarded: [api, ops, account, echo-udp]", "guarded: [api, ops]")
	testutil.Edit(t, root, "deploy/chart/templates/echo.yaml", "{{- range .Values.stowage.l4 }}", "{{- range .Values.stowage.routes }}")
	if res := run(t, root); warned(res) {
		t.Fatalf("no L4 route published: %+v", res.Findings)
	}
}

// The front's or a route's interface, a service's interception, a role's forwarding and a
// table's feeds without a kairos shape are warned: only the VM applies them.
func TestVMFirewallOnlyKeysWithoutKairosWarn(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "  kairos:\n    base: "+testutil.KairosPin(t, root, "base")+"\n    kairos_init: "+testutil.KairosPin(t, root, "kairos_init")+"\n    disk_formats: [raw, qcow2, ova, vhd, gce, iso, netboot]\n    cloud_publish: [aws, azure, gcp]\n    disks: opt-in   # always: every ship publishes the disks; opt-in (the default): a ship asked to (--disks)\n    health_gate: { deadline_s: 600, deadline_after_reset_s: 1800, poll_s: 30 }\n    host_api: { api: [status, sets] }   # the api reads the VM's state and feeds ingest's sets through the host daemon, and nothing else; a list ([api]) gives every group\n    "+vmSizeLine+"   # vm create's least and default size\n", "")
	testutil.Write(t, root, "audit-allow.yaml", "") // its entries are the OS bundle's, which the release no longer carries
	res := run(t, root)
	if errs := errorsOf(res); len(errs) > 0 {
		t.Fatalf("errors:\n%s", strings.Join(errs, "\n"))
	}
	// The front's and a route's interface too, a service's interception and a role's forwarding:
	// only the VM's firewall is Stowage's.
	var got []string
	for _, f := range res.Findings {
		if f.Severity != Warning {
			t.Errorf("not a warning: %s", f)
		}
		got = append(got, f.String())
	}
	for _, want := range []string{
		"front.interfaces: only the VM's firewall is Stowage's (a kairos shape): a Docker host holds it in DOCKER-USER once its operator consents",
		"l4.routes[1].interfaces: only the VM's firewall is Stowage's (a kairos shape): a Docker host holds it in DOCKER-USER once its operator consents",
		"services.vpn.transparent: only the VM's firewall is Stowage's (a kairos shape)",
		"host.interfaces.vpn0.forward: only the VM's firewall is Stowage's (a kairos shape)",
		"services.api.feeds: only the VM's app socket feeds a table's sets (a kairos shape)",
	} {
		if !slices.ContainsFunc(got, func(g string) bool { return strings.Contains(g, want) }) {
			t.Errorf("no %q in %q", want, got)
		}
	}
	if len(got) != 5 {
		t.Errorf("findings: %q", got)
	}
}

// A service on the host's network with the docker shape alone is warned: it listens past Stowage.
func TestHostNetworkOnDockerWarns(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "stateless")
	testutil.Edit(t, root, "deploy/compose.yaml", "    image: ${STOWAGE_IMAGE_SERVER}\n", "    image: ${STOWAGE_IMAGE_SERVER}\n    network_mode: host\n")
	res := run(t, root)
	if len(res.Findings) != 1 || res.Findings[0].Severity != Warning || !strings.Contains(res.Findings[0].String(), "network_mode: host: the service listens on the host past Stowage") {
		t.Fatalf("findings: %+v", res.Findings)
	}
}

// A tun device an administrator names (wg0, as wireguard-go's) is no name the kernel gives: the
// role's service may give it.
func TestTunDeviceAnAdministratorNames(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, "stowage.yaml", "    vpn0: { kind: tun,", "    vpn0: { kind: tun, device: wg0,")
	if res := run(t, root); len(res.Findings) != 0 {
		t.Errorf("findings: %+v", res.Findings)
	}
}

// A service given the host's powers is warned, each key on its own, never refused.
func TestHostPrivilegesWarn(t *testing.T) {
	t.Parallel()
	const img, vol = "    image: ${STOWAGE_IMAGE_SERVER}\n", "      - state:/state\n"
	for _, c := range []struct{ old, add, want string }{
		{img, "    privileged: true\n", "services.server.privileged: true: the container holds every power of the host's root"},
		{img, "    cap_add: [NET_ADMIN, SYS_TIME]\n", "services.server.cap_add: NET_ADMIN, SYS_TIME: powers of the host's root beyond Docker's defaults"},
		{img, "    cap_add: [CHOWN, net_admin, CAP_SETUID]\n", "services.server.cap_add: net_admin: powers of the host's root beyond Docker's defaults"},
		{img, "    cap_add: [ALL]\n", "services.server.cap_add: ALL: powers of the host's root beyond Docker's defaults"},
		{img, "    cap_add: [\"${EXTRA_CAP:-CHOWN}\"]\n", "services.server.cap_add: ${EXTRA_CAP:-CHOWN}: powers of the host's root beyond Docker's defaults"},
		{img, "    cap_drop: [ALL]\n    cap_add: [CHOWN, NET_ADMIN]\n", "services.server.cap_add: NET_ADMIN: powers of the host's root beyond Docker's defaults"},
		{img, "    cap_add: [NET_ADMIN, cap_net_admin, SYS_TIME]\n", "services.server.cap_add: NET_ADMIN, SYS_TIME: powers"},
		{img, "    cap_add: [NET_ADMIN, \"\", ~]\n", "services.server.cap_add: NET_ADMIN, \"\", null: powers"},
		{img, "    cap_add: [\"\"]\n", "services.server.cap_add: \"\": powers"},
		{img, "    pid: host\n", "services.server.pid: host: the service sees and signals every process of the host"},
		{vol, "      - /var/run/docker.sock:/var/run/docker.sock:ro\n", "services.server.volumes: the Docker socket is mounted"},
		{vol, "      - { type: bind, source: /run/docker.sock, target: /d.sock }\n", "services.server.volumes: the Docker socket is mounted"},
		{vol, "      - { source: /var/run/docker.sock, target: /d.sock }\n", "services.server.volumes: the Docker socket is mounted"},
		{vol, "      - /var/run:/host/run:ro\n", "services.server.volumes: the Docker socket is mounted"},
		{vol, "      - /:/host:ro\n", "services.server.volumes: the Docker socket is mounted"},
		{vol, "      - ${SOCK:-/var/run/docker.sock}:/var/run/docker.sock\n", "services.server.volumes: the Docker socket is mounted"},
		{vol, "      - /run/dbus/system_bus_socket:/run/dbus/system_bus_socket\n", "services.server.volumes: the host's system bus socket is mounted"},
		{vol, "      - /var/run/dbus:/var/run/dbus:ro\n", "services.server.volumes: the host's system bus socket is mounted"},
		{vol, "      - { type: bind, source: /run/dbus/, target: /bus }\n", "services.server.volumes: the host's system bus socket is mounted"},
		{vol, "      - /run:/host/run\n", "services.server.volumes: the Docker socket is mounted"},
		{img, "    privileged: ${PRIVILEGED:-true}\n", "services.server.privileged: ${PRIVILEGED:-true}, which only a run knows"},
		{img, "    privileged: \"1\"\n", "services.server.privileged: 1, which only a run knows or Compose does not read as a boolean"},
		{img, "    privileged: \"Yes\"\n", "services.server.privileged: true"},
		{img, "    privileged: \"on\"\n", "services.server.privileged: true"},
	} {
		root := testutil.CopyExample(t, "stateless")
		testutil.Edit(t, root, "deploy/compose.yaml", c.old, c.old+c.add)
		res := run(t, root)
		if len(res.Findings) != 1 || res.Findings[0].Severity != Warning || !strings.Contains(res.Findings[0].String(), c.want) {
			t.Errorf("%q: findings %+v", c.add, res.Findings)
		}
	}
	// A service confining itself to some of Docker's defaults holds nothing beyond them.
	for _, caps := range []string{"    cap_drop: [ALL]\n    cap_add: [CHOWN, SETUID, cap_setgid]\n",
		"    cap_add: [CHOWN, DAC_OVERRIDE, FSETID, FOWNER, MKNOD, NET_RAW, SETGID, SETUID, SETFCAP, SETPCAP, NET_BIND_SERVICE, SYS_CHROOT, KILL, AUDIT_WRITE]\n", "    cap_add: [SETPCAP]\n", "    cap_add: []\n"} {
		root := testutil.CopyExample(t, "stateless")
		testutil.Edit(t, root, "deploy/compose.yaml", img, img+caps)
		for _, f := range run(t, root).Findings {
			if strings.Contains(f.String(), "cap_add") {
				t.Errorf("%q: %s", caps, f)
			}
		}
	}
	// What a service extends is its own: the base and the service are both warned.
	root := testutil.CopyExample(t, "stateless")
	testutil.Edit(t, root, "deploy/compose.yaml", img, img+"    pid: host\n    cap_add: [NET_ADMIN]\n")
	testutil.Edit(t, root, "deploy/compose.yaml", "\nconfigs:\n", "  relay:\n    extends: server\n\nconfigs:\n")
	var got []string
	for _, f := range run(t, root).Findings {
		got = append(got, f.String())
	}
	for _, want := range []string{"services.relay.pid: host", "services.relay.cap_add: NET_ADMIN", "services.server.pid: host"} {
		if !slices.ContainsFunc(got, func(s string) bool { return strings.Contains(s, want) }) {
			t.Errorf("no %q in %q", want, got)
		}
	}
	// What gives none: privileged false, another socket.
	root = testutil.CopyExample(t, "stateless")
	testutil.Edit(t, root, "deploy/compose.yaml", img, img+"    privileged: \"off\"\n")
	testutil.Edit(t, root, "deploy/compose.yaml", "  server:\n", "  other:\n    image: ${STOWAGE_IMAGE_SERVER}\n    privileged: false\n    restart: \"no\"\n  server:\n")
	testutil.Edit(t, root, "deploy/compose.yaml", vol, vol+"      - /run/other.sock:/run/other.sock\n      - /run/dbus-other:/run/dbus-other\n      - /run/user/1000/bus:/run/user/1000/bus\n      - /var/lib/data:/data\n      - /var/run/docker.sock\n      - ${DATA:-/srv/data}:/data2\n")
	if res := run(t, root); len(res.Findings) != 0 {
		t.Errorf("findings %+v", res.Findings)
	}
}

// A chart that never reads the files Secret is warned while a file input is asked on Kubernetes.
func TestChartNotReadingTheFilesSecretWarns(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, "deploy/chart/templates/api.yaml", ".Values.stowage.files", ".Values.api.files")
	res := run(t, root)
	if len(res.Findings) != 1 || !strings.Contains(res.Findings[0].String(), "no template reads .Values.stowage.files") {
		t.Fatalf("findings: %+v", res.Findings)
	}
	// No such input on the shape, no warning.
	testutil.Edit(t, root, "stowage.yaml", "type: pem, optional: true }", "type: pem, optional: true, shapes: [docker, kairos] }")
	if res := run(t, root); len(res.Findings) != 0 {
		t.Fatalf("findings: %+v", res.Findings)
	}
}

// A chart that never reads the Secret of the secrets delivered as files is warned while one is.
func TestChartNotReadingTheSecretFilesWarns(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, "deploy/chart/templates/api.yaml", ".Values.stowage.secretFiles", ".Values.api.secretFiles")
	res := run(t, root)
	if len(res.Findings) != 1 || !strings.Contains(res.Findings[0].String(), "no template reads .Values.stowage.secretFiles") {
		t.Fatalf("findings: %+v", res.Findings)
	}
	// None delivered so on the shape, no warning.
	testutil.Edit(t, root, "stowage.yaml", "gen: hex32, as_file: true }", "gen: hex32 }")
	testutil.Edit(t, root, "deploy/compose.yaml", "      - ${STOWAGE_SECRET_FILE_ENCRYPTION_KEY}:/run/secrets/encryption_key:ro\n", "")
	testutil.Edit(t, root, "stowage.yaml", "optional: true, as_file: true }", "optional: true, as_file: true, shapes: [docker, kairos] }")
	if res := run(t, root); len(res.Findings) != 0 {
		t.Fatalf("findings: %+v", res.Findings)
	}
}

// A chart that never reads the L4 routes is warned: they would not be published on Kubernetes.
func TestChartNotReadingTheL4RoutesWarns(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, "deploy/chart/templates/echo.yaml", "{{- range .Values.stowage.l4 }}", "{{- range list }}")
	res := run(t, root)
	if len(res.Findings) != 1 || !strings.Contains(res.Findings[0].String(), "no template reads .Values.stowage.l4") {
		t.Fatalf("findings: %+v", res.Findings)
	}
}

// routes is a template holding an Ingress.
const routes = "apiVersion: networking.k8s.io/v1\nkind: Ingress\nmetadata:\n  name: {{ .Release.Name }}-web\n"

// setK8sLists sets the full example's shapes.kubernetes.unserved and guarded ("" leaves
// the key out).
func setK8sLists(t *testing.T, root, unserved, guarded string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, specFile))
	if err != nil {
		t.Fatal(err)
	}
	for key, v := range map[string]string{"unserved": unserved, "guarded": guarded} {
		i := slices.IndexFunc(strings.SplitAfter(string(b), "\n"), func(l string) bool { return strings.HasPrefix(l, "    "+key+": [") })
		if i < 0 {
			t.Fatalf("the full example has no shapes.kubernetes.%s line to set", key)
		}
		with := ""
		if v != "" {
			with = "    " + key + ": " + v + "\n"
		}
		testutil.Edit(t, root, specFile, strings.SplitAfter(string(b), "\n")[i], with)
	}
}

// guardWarnings are the front routes a run warns as served by the chart's ingress; any other
// finding fails the test.
func guardWarnings(t *testing.T, res *Result) (routes []string) {
	t.Helper()
	for _, f := range res.Findings {
		s := f.String()
		if !strings.Contains(s, ": on Kubernetes the chart's ingress may serve the route") {
			t.Errorf("finding %q", s)
			continue
		}
		_, rest, _ := strings.Cut(s, "]: ")
		name, _, _ := strings.Cut(rest, ":")
		routes = append(routes, name)
	}
	return routes
}

// The chart may route to its Services when a template — the chart's or a subchart's, vendored as a
// directory or an archive, nested ones included — names a routing resource or a kind it computes;
// a Service of any type is none; an archive that cannot be read may, so it counts.
func TestChartMayRoute(t *testing.T) {
	t.Parallel()
	ingress := "apiVersion: networking.k8s.io/v1\nkind: Ingress\nmetadata:\n  name: x\n"
	service := "apiVersion: v1\nkind: Service\nmetadata:\n  name: x\n"
	for name, c := range map[string]struct {
		path, content string
		warns         bool
	}{
		"ingress":                     {"templates/r.yaml", ingress, true},
		"httproute":                   {"templates/r.yaml", "kind: \"HTTPRoute\"   # api\n", true},
		"grpcroute":                   {"templates/r.yaml", "kind: GRPCRoute\n", true},
		"tcproute":                    {"templates/r.yaml", "kind: TCPRoute\n", true},
		"traefik":                     {"templates/r.yaml", "kind: IngressRoute\n", true},
		"nginx":                       {"templates/r.yaml", "kind: VirtualServer\n", true},
		"computed kind":               {"templates/r.yaml", "kind: {{ .Values.routeKind }}\n", true},
		"ingress class":               {"templates/r.yaml", "kind: IngressClass\n", false},
		"cluster ip service":          {"templates/s.yaml", service + "spec:\n  type: ClusterIP\n", false},
		"nodeport service":            {"templates/s.yaml", service + "spec:\n  type: NodePort\n", false},
		"loadbalancer service":        {"templates/s.yaml", service + "spec:\n  type: \"LoadBalancer\"\n", false},
		"computed type":               {"templates/s.yaml", service + "spec:\n  type: {{ .Values.service.type }}\n", false},
		"nodeport secret":             {"templates/s.yaml", "kind: Secret\ntype: NodePort\n", false},
		"templated name":              {"templates/c.yaml", "{apiVersion: v1, kind: ConfigMap, metadata: {name: {{ .Release.Name }}-cfg}}\n", false},
		"kind after an action":        {"templates/r.yaml", "{{- if .Values.ingress.enabled }}kind: Ingress\n{{- end }}\n", true},
		"skipper":                     {"templates/r.yaml", "kind: RouteGroup\n", true},
		"named kind, an action after": {"templates/r.yaml", "kind: Ingress {{- /* public */}}\n", true},
		"quoted computed kind":        {"templates/r.yaml", "kind: \"{{ .Values.kind }}\"\n", true},
		"action right after":          {"templates/r.yaml", "kind: HTTPRoute{{ \"\" }}\n", true},
		"tagged kind":                 {"templates/r.yaml", "kind: !!str HTTPRoute\n", true},
		"anchored kind":               {"templates/r.yaml", "kind: &k Ingress\n", true},
		"commented kind":              {"templates/r.yaml", "# kind: Ingress\nkind: ConfigMap\n", false},
		"action-commented kind":       {"templates/r.yaml", "{{/* kind: Ingress\n*/}}\nkind: ConfigMap\n", false},
		"kind on the next line":       {"templates/r.yaml", "kind:\n  Ingress\n", false},
		"comment after the kind":      {"templates/r.yaml", "kind: Ingress # the web\n", true},
		"directory":                   {"charts/web/templates/ingress.yaml", ingress, true},
		"directory service":           {"charts/web/templates/svc.yaml", service, false},
		"archive":                     {"charts/web-1.0.0.tgz", chartArchive(t, "web", map[string]string{"templates/ingress.yaml": ingress}), true},
		"archive service":             {"charts/web-1.0.0.tgz", chartArchive(t, "web", map[string]string{"templates/svc.yaml": service, "values.yaml": ingress}), false},
		"archive in archive":          {"charts/web-1.0.0.tgz", chartArchive(t, "web", map[string]string{"charts/edge-1.0.0.tgz": chartArchive(t, "edge", map[string]string{"templates/route.yaml": strings.Replace(ingress, "Ingress", "HTTPRoute", 1)})}), true},
		"unreadable archive":          {"charts/web-1.0.0.tgz", brokenArchive(t), true},
		"archive of ./ entries":       {"charts/web-1.0.0.tgz", chartArchive(t, "web", map[string]string{"charts/edge-1.0.0.tgz": chartArchive(t, "./edge", map[string]string{"templates/route.yaml": ingress})}), true},
		"json":                        {"templates/r.yaml", `{"apiVersion": "networking.k8s.io/v1", "kind": "Ingress", "metadata": {"name": "x"}}`, true},
		"flow":                        {"templates/r.yaml", "{apiVersion: gateway.networking.k8s.io/v1, kind: HTTPRoute, metadata: {name: x}}\n", true},
		"flow class":                  {"templates/r.yaml", "{apiVersion: networking.k8s.io/v1, kind: IngressClass, metadata: {name: x}}\n", false},
	} {
		c0 := &helm.Chart{Files: []helm.File{{Name: c.path, Data: []byte(c.content)}}}
		if got := chartMayRoute(c0); got != c.warns {
			t.Errorf("%s: chartMayRoute %v", name, got)
		}
	}
	for _, k := range routingKinds {
		for _, line := range []string{"kind: " + k + "\n", "kind: \"" + k + "\" # x\n", "{kind: " + k + ", metadata: {}}\n"} {
			if c := (&helm.Chart{Files: []helm.File{{Name: "templates/r.yaml", Data: []byte(line)}}}); !chartMayRoute(c) {
				t.Errorf("%q: chartMayRoute false", line)
			}
		}
		if c := (&helm.Chart{Files: []helm.File{{Name: "templates/r.yaml", Data: []byte("kind: " + k + "Class\n")}}}); chartMayRoute(c) {
			t.Errorf("%sClass: chartMayRoute true", k)
		}
	}
}

// A chart that routes to none of its Services (the full example's: Services, and NodePort ones for
// its L4 routes) warns of no guarded route, whichever the lists hold.
func TestAGuardedRouteOnAChartWithoutRoutingIsNotWarned(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	setK8sLists(t, root, "", "")
	if res := run(t, root); slices.ContainsFunc(res.Findings, func(f Finding) bool { return strings.Contains(f.String(), "may serve the route") }) {
		t.Errorf("findings %v", res.Findings)
	}
}

// While the chart may route to its Services, each guarded route is warned, naming its guards and
// the keys that answer it.
func TestAGuardedRouteOnAChartsIngressWarnsInFull(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	setK8sLists(t, root, "", "[echo-udp]") // the L4 route's list is the cluster's
	testutil.Write(t, root, "deploy/chart/templates/routes.yaml", routes)
	var got []string
	for _, f := range run(t, root).Findings {
		got = append(got, f.String())
	}
	hint := func(r string) string {
		return "the chart's ingress must, or the route is open on the cluster; list " + r + " in shapes.kubernetes.unserved if the chart does not serve it, or in shapes.kubernetes.guarded if the chart's ingress or the operator's enforces them"
	}
	want := []string{
		"warning: front.routes[1]: api: on Kubernetes the chart's ingress may serve the route, and Stowage enforces none of its guards there (forward_auth): " + hint("api"),
		"warning: front.routes[2]: ingest: on Kubernetes the chart's ingress may serve the route, and Stowage enforces none of its guards there (allow_input): " + hint("ingest"),
		"warning: front.routes[3]: ops: on Kubernetes the chart's ingress may serve the route, and Stowage enforces none of its guards there (client_auth, basic_auth): " + hint("ops"),
		"warning: front.routes[5]: account: on Kubernetes the chart's ingress may serve the route, and Stowage enforces none of its guards there (forward_auth): " + hint("account"),
	}
	if !slices.Equal(got, want) {
		t.Errorf("findings %q", got)
	}
}

// A route in shapes.kubernetes.guarded or unserved is not warned, the chart's other guarded
// routes still are; lint takes either list at the publisher's word.
func TestKubernetesRouteLists(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		unserved, guarded, template string
		want                        []string
	}{
		"operator guards": {"", "[api, echo-udp]", routes, []string{"ingest", "ops", "account"}},
		"unserved":        {"[ingest]", "[echo-udp]", routes, []string{"api", "ops", "account"}},
		"both lists":      {"[ingest]", "[api, ops, account, echo-udp]", routes, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := testutil.CopyExample(t, "full")
			setK8sLists(t, root, c.unserved, c.guarded)
			testutil.Write(t, root, "deploy/chart/templates/routes.yaml", c.template)
			if routes := guardWarnings(t, run(t, root)); !slices.Equal(routes, c.want) {
				t.Errorf("%s: routes %q, want %q", name, routes, c.want)
			}
		})
	}
}

// brokenArchive is a packaged chart whose Chart.yaml helm reads, followed by a header tar refuses.
func brokenArchive(t *testing.T) string {
	t.Helper()
	var tb bytes.Buffer
	tw := tar.NewWriter(&tb)
	chart := "apiVersion: v2\nname: web\nversion: 1.0.0\n"
	if err := tw.WriteHeader(&tar.Header{Name: "web/Chart.yaml", Mode: 0o644, Size: int64(len(chart)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(chart)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Flush(); err != nil {
		t.Fatal(err)
	}
	tb.Write(bytes.Repeat([]byte("x"), 512))
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	if _, err := zw.Write(tb.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// chartArchive is a packaged chart named name holding files (by their path inside the chart); a
// name starting with ./ gives its entries that prefix, as some archivers write them.
func chartArchive(t *testing.T, name string, files map[string]string) string {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	tw := tar.NewWriter(zw)
	files["Chart.yaml"] = "apiVersion: v2\nname: " + strings.TrimPrefix(name, "./") + "\nversion: 1.0.0\n"
	for _, p := range slices.Sorted(maps.Keys(files)) {
		if err := tw.WriteHeader(&tar.Header{Name: name + "/" + p, Mode: 0o644, Size: int64(len(files[p])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(files[p])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// A disk-pressure hook with neither the docker nor the kairos shape is warned: only the VM's host
// daemon and a Docker install's timer act on it.
func TestDiskPressureWithoutKairosOrDockerWarns(t *testing.T) {
	t.Parallel()
	warned := func(res *Result) bool {
		for _, f := range res.Findings {
			if f.Where == "hooks.maintenance.disk_pressure" && strings.Contains(f.Message, "with neither shape, nothing does") {
				return true
			}
		}
		return false
	}
	if warned(run(t, testutil.CopyExample(t, "full"))) {
		t.Fatal("warned with a kairos shape")
	}
	root := testutil.CopyExample(t, "minimal")
	testutil.Edit(t, root, specFile, "    env: [ADMIN_EMAIL]\n", "    env: [ADMIN_EMAIL]\n  maintenance:\n    disk_pressure: { soft_pct: 75, hard_pct: 90, post: \"http://api:8000/purge\" }\n")
	if warned(run(t, root)) {
		t.Fatal("warned with a kairos shape")
	}
	// The kairos shape removed: from its key to the end of the spec.
	raw, err := os.ReadFile(filepath.Join(root, specFile))
	if err != nil {
		t.Fatal(err)
	}
	i := strings.Index(string(raw), "  kairos:\n")
	if i < 0 {
		t.Fatal("no kairos shape in the minimal example")
	}
	testutil.Edit(t, root, specFile, string(raw[i:]), "")
	if warned(run(t, root)) {
		t.Fatal("warned with a docker shape")
	}
	testutil.Edit(t, root, specFile, "  docker: {}\n", "")
	if res := run(t, root); !warned(res) {
		t.Fatalf("findings: %+v", res.Findings)
	}
}

// A chart that never reads the release's images is warned: its pods would not run them by digest.
func TestChartNotReadingTheImagesWarns(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "minimal")
	testutil.Edit(t, root, "deploy/chart/templates/_helpers.tpl", "index .root.Values.stowage.images .key", "index .root.Values.images .key")
	res := run(t, root)
	if errs := errorsOf(res); len(errs) > 0 {
		t.Fatalf("errors:\n%s", strings.Join(errs, "\n"))
	}
	if len(res.Findings) != 1 || !strings.Contains(res.Findings[0].Message, "no template reads .Values.stowage.images") {
		t.Fatalf("findings: %+v", res.Findings)
	}
}

// A chart that never reads the Secret `<short>-stow k8s` writes is warned while the release has a
// secret or an input on Kubernetes, and not once it has none.
func TestChartNotReadingTheSecretWarns(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "minimal")
	testutil.Edit(t, root, "deploy/chart/templates/web.yaml", "with .Values.stowage.secret", "with .Values.stowage.secretName")
	res := run(t, root)
	if errs := errorsOf(res); len(errs) > 0 {
		t.Fatalf("errors:\n%s", strings.Join(errs, "\n"))
	}
	if len(res.Findings) != 1 || !strings.Contains(res.Findings[0].Message, "no template reads .Values.stowage.secret") {
		t.Fatalf("findings: %+v", res.Findings)
	}
	testutil.Edit(t, root, specFile, "  - { key: SESSION_SECRET,    gen: hex32 }\n  - { key: POSTGRES_PASSWORD, gen: pass18 }\n", "")
	testutil.Edit(t, root, specFile, `  - { key: ADMIN_EMAIL, prompt: "Administrator email", required: true }`, `  - { key: ADMIN_EMAIL, prompt: "Administrator email", required: true, shapes: [docker] }`)
	for _, f := range run(t, root).Findings {
		if strings.Contains(f.Message, ".Values.stowage.secret") {
			t.Errorf("warned with nothing to read: %s", f.Message)
		}
	}
	// A file input alone reads the files Secret, not this one.
	testutil.Edit(t, root, specFile, `required: true, shapes: [docker] }`, `required: true, shapes: [docker] }
  - { key: CA, prompt: "CA", type: file, optional: true }`)
	for _, f := range run(t, root).Findings {
		if strings.Contains(f.Message, ".Values.stowage.secret") {
			t.Errorf("warned for a file input: %s", f.Message)
		}
	}
}

// A chart of a project whose images need the pull account, that never reads the pull Secret, is
// warned.
func TestChartNotReadingThePullSecretWarns(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, "deploy/chart/templates/_helpers.tpl", "with .Values.stowage.pullSecret", "with .Values.pullSecret")
	res := run(t, root)
	if errs := errorsOf(res); len(errs) > 0 {
		t.Fatalf("errors:\n%s", strings.Join(errs, "\n"))
	}
	if len(res.Findings) != 1 || !strings.Contains(res.Findings[0].Message, "no template reads .Values.stowage.pullSecret") {
		t.Fatalf("findings: %+v", res.Findings)
	}
}

// A chart that never gives its pods the network settings `k8s install --unsafe-sysctls` sets is
// warned.
func TestChartNotReadingTheSysctlsWarns(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "stateless")
	testutil.Edit(t, root, "deploy/chart/templates/server.yaml", "with .Values.stowage.sysctls", "with .Values.sysctls")
	res := run(t, root)
	if errs := errorsOf(res); len(errs) > 0 {
		t.Fatalf("errors:\n%s", strings.Join(errs, "\n"))
	}
	if len(res.Findings) != 1 || !strings.Contains(res.Findings[0].Message, "no template reads .Values.stowage.sysctls") {
		t.Fatalf("findings: %+v", res.Findings)
	}
}

func TestCustomFrontendWarns(t *testing.T) {
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, "provision/Dockerfile", "FROM python", "# syntax=registry.example.com/frontend:1\nFROM python")
	res := run(t, root)
	if errs := errorsOf(res); len(errs) > 0 {
		t.Fatalf("errors:\n%s", strings.Join(errs, "\n"))
	}
	warned := false
	for _, f := range res.Findings {
		warned = warned || strings.Contains(f.Message, "cannot be checked")
	}
	if !warned {
		t.Error("custom frontend not warned")
	}
}

func TestChannelNameIsATag(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{
		"stable": true, "lts.2": true, "release_candidate": true, "1-x": true,
		strings.Repeat("a", 128): true, strings.Repeat("a", 129): false,
		"": false, "Beta": false, "-x": false, "x-": false, "a..b": false, "a/b": false,
	} {
		if ChannelName(name) != want {
			t.Errorf("%q: %v", name, !want)
		}
	}
}

// A service's profiles are its own and those of the service it extends, as compose joins them.
func TestServiceProfilesJoinTheBase(t *testing.T) {
	t.Parallel()
	p, err := ServiceProfiles([]byte("services:\n  base: { image: x, profiles: [a] }\n  child: { extends: base, profiles: [b] }\n  plain: { image: x }\n"))
	if err != nil || !slices.Equal(p["child"], []string{"b", "a"}) || !slices.Equal(p["base"], []string{"a"}) || p["plain"] != nil {
		t.Fatalf("%v %v", p, err)
	}
}

// A service's devices are its host paths, in both syntaxes, joined with those of its base.
func TestServiceDevicesJoinTheBase(t *testing.T) {
	t.Parallel()
	d, err := ServiceDevices([]byte("services:\n  base: { image: x, devices: [\"/dev/ttyUSB0:/dev/ttyS0:rwm\"] }\n" +
		"  child: { extends: base, devices: [{ source: /dev/dri/renderD128, target: /dev/dri/renderD128 }, /dev/net/tun] }\n  plain: { image: x }\n"))
	if err != nil || !slices.Equal(d["child"], []string{"/dev/dri/renderD128", "/dev/net/tun", "/dev/ttyUSB0"}) || !slices.Equal(d["base"], []string{"/dev/ttyUSB0"}) || d["plain"] != nil {
		t.Fatalf("%v %v", d, err)
	}
}

// A service reads a key in its environment by name or interpolated, its base's included; another
// service, an absent one and a literal $$ read none.
func TestServiceReads(t *testing.T) {
	t.Parallel()
	raw := []byte("x-mounts: &mounts { volumes: [\"${STOWAGE_SECRET_FILE_ALIAS_PW}:/pw\"] }\nservices:\n  base: { image: x, environment: { PW: \"${DB_PW}\" } }\n  db: { extends: base }\n" +
		"  list: { image: x, environment: [TOKEN, \"LIT=$$TOKEN2\"] }\n" +
		"  filed: { image: x, volumes: [\"${STOWAGE_SECRET_FILE_PG_PW}:/run/secrets/pw:ro\"] }\n  child: { extends: { service: filed } }\n" +
		"  cmd: { image: x, command: [\"--token=${CMD_TOKEN:-x}\"] }\n" +
		"  envfiled: { image: x, env_file: [.env] }\n  labelled: { image: x, labels: { 1: \"${LABEL_PW}\" } }\n" +
		"  secreted: { image: x, secrets: [pw, { source: other }] }\n  configured: { image: x, configs: [{ source: conf }] }\n" +
		"  aliased: { <<: *mounts, image: x }\n" +
		"secrets:\n  pw: { file: \"${STOWAGE_SECRET_FILE_TOP_PW}\" }\n  other: { environment: OTHER_PW }\n  unused: { file: \"${STOWAGE_SECRET_FILE_UNUSED_PW}\" }\n" +
		"configs:\n  conf: { content: \"token=${CONF_TOKEN}\" }\n")
	for _, c := range []struct {
		svc, key string
		want     bool
	}{{"db", "DB_PW", true}, {"base", "DB_PW", true}, {"list", "TOKEN", true}, {"list", "TOKEN2", false}, {"list", "DB_PW", false}, {"none", "DB_PW", false},
		{"filed", "PG_PW", true}, {"child", "PG_PW", true}, {"cmd", "CMD_TOKEN", true}, {"cmd", "TOKEN", false},
		{"secreted", "TOP_PW", true}, {"secreted", "UNUSED_PW", false}, {"secreted", "OTHER_PW", true}, {"configured", "CONF_TOKEN", true}, {"aliased", "ALIAS_PW", true}, {"cmd", "ALIAS_PW", false},
		{"envfiled", "ANY_KEY", true}, {"labelled", "LABEL_PW", true}} {
		if got, err := ServiceReads(raw, c.svc, c.key); err != nil || got != c.want {
			t.Errorf("%s %s: %v %v", c.svc, c.key, got, err)
		}
	}
}

// A volume is mounted by its key in the short syntax and the long one, a bind mount never.
func TestMountsVolume(t *testing.T) {
	t.Parallel()
	vols := []any{"data:/var/lib/data", "./conf:/etc/conf:ro", map[string]any{"type": "volume", "source": "keys", "target": "/keys"},
		map[string]any{"type": "bind", "source": "spool", "target": "/spool"}}
	for key, want := range map[string]bool{"data": true, "keys": true, "spool": false, "conf": false} {
		if mountsVolume(vols, key) != want {
			t.Errorf("%s: want %v", key, want)
		}
	}
}

// An L4 route's address is a host name or an IP address, never with a port, a scheme or a zone.
func TestCheckL4Address(t *testing.T) {
	t.Parallel()
	for v, ok := range map[string]bool{
		"": true, "localhost": true, "data.example.com": true, "192.0.2.7": true, "fd00::7": true,
		"data.example.com:7443": false, "tcp://data.example.com": false, "fe80::1%eth0": false, "Data.example.com": false,
		"[fd00::7]": false, "192.168.1": false, "data.99999999999999999999": false, "10.0.0.300": false, "-data.example.com": false, "data..example.com": false,
	} {
		if err := CheckL4Address(v); (err == nil) != ok {
			t.Errorf("%q: %v", v, err)
		}
	}
}

// Whatever it accepts makes an endpoint net.SplitHostPort reads back as that address.
func FuzzCheckL4Address(f *testing.F) {
	for _, s := range []string{"localhost", "fd00::7", "192.0.2.7", "a.b:1", "[::1]", "x/y"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, v string) {
		if CheckL4Address(v) != nil || v == "" {
			return
		}
		host, port, err := net.SplitHostPort(net.JoinHostPort(v, "7443"))
		if err != nil || host != v || port != "7443" || strings.ContainsAny(v, "/ \t\n'\"") {
			t.Fatalf("%q accepted: %q %q %v", v, host, port, err)
		}
	})
}

// An L4 route's bind address is an IP address, never a host name, a port or a zone.
func TestCheckL4Bind(t *testing.T) {
	t.Parallel()
	for v, ok := range map[string]bool{
		"": true, "192.0.2.7": true, "2001:db8::7": true, "0.0.0.0": true, "::": true,
		"localhost": false, "192.0.2.7:443": false, "[2001:db8::7]": false, "fe80::1%eth0": false, "10.0.0.300": false, " 192.0.2.7": false,
	} {
		if err := CheckL4Bind(v); (err == nil) != ok {
			t.Errorf("%q: %v", v, err)
		}
	}
}

// Whatever it accepts is written literally into the compose file Compose interpolates, and
// dialed: hex digits, dots and colons alone.
func FuzzCheckL4Bind(f *testing.F) {
	for _, s := range []string{"192.0.2.7", "::1", "fe80::1%eth0", "${X}", "1.2.3.4:5"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, v string) {
		if CheckL4Bind(v) != nil {
			return
		}
		if strings.Trim(v, "0123456789abcdefABCDEF.:") != "" {
			t.Fatalf("%q accepted", v)
		}
	})
}

// memShares is examples/full's services block, which gives two services a memory share.
const memShares = `services:                                                      # what a compose service asks of the host, beyond its compose file
  postgres: { memory: { percent: 25, max: 16G } }              # percent of the host's RAM, recomputed at each start, capped at 16 GiB
  api: { memory: { percent: 10, min: 256M }, cpus: { percent: 50, min: 1, max: 8 }, feeds: [ingest], update: start-first, update_signal: SIGUSR2, update_socket: /run/atlas/handoff, update_ready: ready, update_decline_status: 75 }  # 10 % of the host's RAM, never under 256 MiB; half the host's cores beside CPU 0's (1 to 8), recomputed at each start; feeds ingest's sets (a load of its table recreates it too); its new container healthy beside the old before the old stops; the old one told to go once the new one wrote ready; exit 75 asks for stop-first
`

// servicesBlock is examples/full's whole services block: its memory shares, then the services' cores,
// nftables table and address of their own.
const servicesBlock = memShares + `  echo: { cpus: 1, irq: on }                                   # a whole core of its own, the NICs' interrupts on it too
  echo-check: { image: { input: CHECK_IMAGE, choices: { ingest: { image: ingest }, api: { image: api } } } }   # the image an input chooses (an install pulls the chosen one alone; gpu: true would ask for an NVIDIA GPU, refused here as the kairos shape runs it)
  ingest: { nftables: { input: INGEST_POSTURE, files: { observe: deploy/ingest.nft, enforce: deploy/ingest-enforce.nft } }, sets: { trusted: TRUSTED_PROBES }, flush_conntrack: true }   # its own nftables table, loaded on the VM, the input picking which; its trusted set filled from an input at each start; the host's connection tracking flushed when another table loads
  relay: { interface: edge, address_input: RELAY_ADDRESS }     # an address of its own on the edge NIC (an ipvlan network)
  vpn: { host_network: true, nftables: deploy/vpn.nft, transparent: [vpn0], front_hosts: host-gateway }   # on the host's network; its table steers vpn0's traffic to its own sockets; the front's domains at Docker's host-gateway address
`

// vmSizeLine is examples/full's shapes.kairos.size.
const vmSizeLine = "size: { min: { cpus: 3, memory: 2G, disk: 20G }, recommended: { cpus: 4, memory: 8G, disk: 40G } }"

// The memory shares at their bounds are clean: 1 % and 90 % each, 90 % together (the errors
// past them are TestEachRuleFiresOnFull's).
func TestMemorySharesBounds(t *testing.T) {
	t.Parallel()
	for _, shares := range []string{"services:\n  postgres: { memory: 1 }\n", "services:\n  postgres: { memory: 90 }\n", "services:\n  postgres: { memory: 60 }\n  api: { memory: 30 }\n"} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, memShares, shares)
		if errs := errorsOf(run(t, root)); len(errs) > 0 {
			t.Errorf("%s: %v", shares, errs)
		}
	}
}

// A maximum at its bounds is clean: the least limit, the compose file's own limit; a size whose
// minimum equals its recommendation is clean.
func TestMemoryShareMaxAndVMSizeBounds(t *testing.T) {
	t.Parallel()
	for _, e := range [][]string{
		{memShares, "services:\n  api: { memory: { percent: 10, max: 64M } }\n"},
		{memShares, "services:\n  postgres: { memory: { percent: 25, max: 256M } }\n"},
		{memShares, "services:\n  api: { memory: { percent: 10, max: 256M } }\n", "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    deploy: { replicas: \"4\" }\n    image: ${STOWAGE_IMAGE_API}\n"},
		{memShares, "services:\n  postgres: { memory: { percent: 25, max: 512M } }\n", "    mem_limit: 256m ", "    scale: 2\n    mem_limit: 256m "},
		{memShares, "services:\n  postgres: { memory: { percent: 25, max: 1536M } }\n", "    mem_limit: 256m ", "    mem_reservation: 1.5g\n    mem_limit: 256m "},
		{vmSizeLine, "size: { min: { cpus: 3, memory: 1G, disk: 16G }, recommended: { cpus: 3, memory: 1G, disk: 16G } }"},
		{vmSizeLine, "size: { recommended: { memory: 1025M } }"},
	} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, e[0], e[1])
		if len(e) == 4 {
			testutil.Edit(t, root, "deploy/compose.yaml", e[2], e[3])
		}
		if errs := errorsOf(run(t, root)); len(errs) > 0 {
			t.Errorf("%s: %v", e[1], errs)
		}
	}
}

// Where every host is a VM of at least size.min, a maximum the percent always passes is warned;
// a Docker host can be of any size.
func TestMemoryShareMaxAlwaysReachedWarns(t *testing.T) {
	t.Parallel()
	warned := func(res *Result) bool {
		for _, f := range res.Findings {
			if f.Severity == Warning && f.Where == "services.postgres.memory.max" {
				return true
			}
		}
		return false
	}
	for share, want := range map[string]bool{
		"{ percent: 25, max: 460M }": true,  // 25 % of the 90 % of 2G its kernel shows is 460.8M: always the maximum
		"{ percent: 25, max: 461M }": false, // just above: under it on the least VM
	} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, memShares, "services:\n  postgres: { memory: "+share+" }\n")
		if warned(run(t, root)) {
			t.Errorf("%s: warned with a Docker shape", share)
		}
		testutil.SetYAML(t, root, specFile, []string{"shapes", "docker"}, nil)
		if res := run(t, root); warned(res) != want {
			t.Errorf("%s on the VM alone: warned %v, findings %+v", share, !want, res.Findings)
		}
	}
}

// On the least VM (2G, 1843.2M shown), a share under 128M with no min is warned; a min, or a
// compose limit at least that, silences it. Shares' floors over the 90 % the shares get are warned.
func TestMemoryShareOnTheLeastVM(t *testing.T) {
	t.Parallel()
	warned := func(res *Result, where string) bool {
		for _, f := range res.Findings {
			if f.Severity == Warning && f.Where == where {
				return true
			}
		}
		return false
	}
	for share, want := range map[string]bool{
		"6":                         true,  // 6 % of 1843.2M is 110.6M
		"7":                         false, // 7 % is 129M
		"{ percent: 6, min: 128M }": false, // a floor stated
		"{ percent: 6, min: 64M }":  false, // any floor stated: the project's call
		"{ percent: 7, max: 127M }": false, // capped under it by the project's own max
		"{ percent: 6, max: 128M }": true,  // a max at it: 110.6M still
		"{ percent: 7, max: 128M }": false, // capped at it
	} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, memShares, "services:\n  api: { memory: "+share+" }\n")
		res := run(t, root)
		if warned(res, "services.api.memory") != want {
			t.Errorf("%s: warned %v, findings %+v", share, !want, res.Findings)
		}
		if errs := errorsOf(res); len(errs) > 0 {
			t.Errorf("%s: %v", share, errs)
		}
	}
	// postgres's compose limit (256m) is its floor: 1 % of it is no warning.
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, memShares, "services:\n  postgres: { memory: 1 }\n")
	if res := run(t, root); warned(res, "services.postgres.memory") {
		t.Errorf("a compose limit over 128M: warned, findings %+v", res.Findings)
	}
	// The floors: postgres's 256M and api's min, against 90 % of 1843.2M (1658.88M).
	for min, want := range map[string]bool{"1402M": false, "1403M": true} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, memShares, "services:\n  postgres: { memory: 25 }\n  api: { memory: { percent: 10, min: "+min+" } }\n")
		if res := run(t, root); warned(res, "services") != want {
			t.Errorf("api's min %s: warned %v, findings %+v", min, !want, res.Findings)
		}
	}
	// The other sides of the min's boundaries are clean: a min equal to the max, 64M for each of 4.
	for _, c := range [][2]string{
		{"services:\n  api: { memory: { percent: 10, min: 1G, max: 1G } }\n", ""},
		{"services:\n  api: { memory: { percent: 10, min: 256M } }\n", "  api:\n    deploy: { replicas: \"4\" }\n    image: ${STOWAGE_IMAGE_API}\n"},
	} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, memShares, c[0])
		if c[1] != "" {
			testutil.Edit(t, root, "deploy/compose.yaml", "  api:\n    image: ${STOWAGE_IMAGE_API}\n", c[1])
		}
		if errs := errorsOf(run(t, root)); len(errs) > 0 {
			t.Errorf("%q: %v", c[0], errs)
		}
	}
	// A min the compose limit always wins over is warned; one over it is not.
	for min, want := range map[string]bool{"256M": true, "268435457": false, "257M": false} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, memShares, "services:\n  postgres: { memory: { percent: 25, min: "+min+" } }\n")
		if res := run(t, root); warned(res, "services.postgres.memory.min") != want {
			t.Errorf("postgres's min %s beside its 256m: warned %v, findings %+v", min, !want, res.Findings)
		}
	}
	// The hint keeps a max the share states.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, memShares, "services:\n  api: { memory: { percent: 6, max: 128M } }\n")
	found := false
	for _, f := range run(t, root).Findings {
		found = found || f.Where == "services.api.memory" && strings.Contains(f.Message, "(memory: { percent: 6, min: <size>, max: 128M })")
	}
	if !found {
		t.Error("the hint drops the share's max")
	}
	// Floors of petabytes saturate, never wrap: still over the least VM.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, memShares, "services:\n  postgres: { memory: { percent: 1, min: 5000p } }\n  api: { memory: { percent: 1, min: 5000p } }\n")
	if res := run(t, root); !warned(res, "services") {
		t.Errorf("floors of 2 × 5000p: not warned, findings %+v", res.Findings)
	}
	// Without a least VM, nothing is computed.
	root = testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, memShares, "services:\n  api: { memory: 1 }\n")
	testutil.SetYAML(t, root, specFile, []string{"shapes", "kairos"}, nil)
	if res := run(t, root); warned(res, "services.api.memory") {
		t.Errorf("without a kairos shape: warned, findings %+v", res.Findings)
	}
}

// "Always the maximum" is the percent's (and the compose floor's) doing, never the min's.
func TestMemoryShareMaxAlwaysReachedIsThePercents(t *testing.T) {
	t.Parallel()
	for share, want := range map[string]bool{
		"api: { memory: { percent: 1, min: 1G, max: 1G } }": false, // the min reaches it, not 1 %
		"postgres: { memory: { percent: 5, max: 256M } }":   true,  // its 256m compose limit is the max
		"postgres: { memory: { percent: 5, max: 257M } }":   false,
	} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, memShares, "services:\n  "+share+"\n")
		testutil.SetYAML(t, root, specFile, []string{"shapes", "docker"}, nil)
		got := false
		for _, f := range run(t, root).Findings {
			got = got || f.Severity == Warning && strings.HasSuffix(f.Where, ".memory.max")
		}
		if got != want {
			t.Errorf("%s: warned %v", share, got)
		}
	}
}

// A long-running service with no restart policy is warned, and the ones with no healthcheck
// together; a one-shot (waited for with service_completed_successfully, or restart: "no") is
// none, a base's restart is inherited, and a project without a docker or kairos shape is not
// checked.
func TestLongRunningServices(t *testing.T) {
	t.Parallel()
	const web = "  web:\n    image: ${STOWAGE_IMAGE_WEB}\n    environment:\n      API_URL: ${STOWAGE_URL_API}\n    healthcheck:\n      test: [\"CMD\", \"wget\", \"-q\", \"-O\", \"/dev/null\", \"http://127.0.0.1:8080/\"]\n      interval: 2s\n      retries: 30\n    restart: unless-stopped\n"
	const noRestart, noHealth = "services.web: no restart policy", "web set no healthcheck"
	findings := func(res *Result) string {
		var b strings.Builder
		for _, f := range res.Findings {
			b.WriteString(f.String() + "\n")
		}
		return b.String()
	}
	for _, c := range []struct {
		name, with string
		edits      [][3]string
		want       []string // the warnings, each a substring; none when empty
	}{
		{"no restart", strings.Replace(web, "    restart: unless-stopped\n", "", 1), nil, []string{noRestart}},
		{"no healthcheck", strings.Replace(web, "    healthcheck:\n      test: [\"CMD\", \"wget\", \"-q\", \"-O\", \"/dev/null\", \"http://127.0.0.1:8080/\"]\n      interval: 2s\n      retries: 30\n", "", 1), nil, []string{noHealth}},
		{"a healthcheck tuning the image's", strings.Replace(web, "      test: [\"CMD\", \"wget\", \"-q\", \"-O\", \"/dev/null\", \"http://127.0.0.1:8080/\"]\n", "", 1), nil, nil},
		{"a healthcheck disabled", strings.Replace(web, "      interval: 2s\n", "      disable: true\n", 1), nil, []string{noHealth}},
		{"a NONE healthcheck", strings.Replace(web, "[\"CMD\", \"wget\", \"-q\", \"-O\", \"/dev/null\", \"http://127.0.0.1:8080/\"]", "[\"NONE\"]", 1), nil, []string{noHealth}},
		{"neither", "  web:\n    image: ${STOWAGE_IMAGE_WEB}\n", nil, []string{noRestart, noHealth}},
		{"deploy's restart policy", strings.Replace(web, "    restart: unless-stopped\n", "    deploy: { restart_policy: { condition: on-failure } }\n", 1), nil, nil},
		{"a one-shot by deploy's condition none", "  web:\n    image: ${STOWAGE_IMAGE_WEB}\n    deploy: { restart_policy: { condition: none } }\n", nil, nil},
		{"a one-shot by restart no", "  web:\n    image: ${STOWAGE_IMAGE_WEB}\n    restart: \"no\"\n", nil, nil},
		{"a one-shot waited for", "  web:\n    image: ${STOWAGE_IMAGE_WEB}\n", [][3]string{{"deploy/compose.yaml", "      postgres:\n        condition: service_healthy\n", "      postgres:\n        condition: service_healthy\n      web:\n        condition: service_completed_successfully\n        restart: true\n"}}, nil},
		{"a base's restart", "  web:\n    extends: api\n    image: ${STOWAGE_IMAGE_WEB}\n    healthcheck:\n      test: [\"CMD\", \"true\"]\n", nil, nil},
	} {
		root := testutil.CopyExample(t, "minimal")
		testutil.Edit(t, root, "deploy/compose.yaml", web, c.with)
		for _, e := range c.edits {
			testutil.Edit(t, root, e[0], e[1], e[2])
		}
		got := findings(run(t, root))
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: no %q in\n%s", c.name, w, got)
			}
		}
		if c.want == nil && strings.Contains(got, "services.web") || c.want == nil && strings.Contains(got, "web set no") {
			t.Errorf("%s: warned\n%s", c.name, got)
		}
	}
	// Kubernetes alone: the chart's pods restart and probe on their own.
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, "deploy/compose.yaml", "    depends_on: [echo, vpn]\n    restart: \"no\"\n", "    depends_on: [echo, vpn]\n")
	if got := findings(run(t, root)); !strings.Contains(got, "services.echo-check: no restart policy") {
		t.Fatalf("the positive control: %s", got)
	}
	testutil.SetYAML(t, root, specFile, []string{"shapes", "docker"}, nil)
	testutil.SetYAML(t, root, specFile, []string{"shapes", "kairos"}, nil)
	if got := findings(run(t, root)); strings.Contains(got, "no restart policy") || strings.Contains(got, "set no healthcheck") {
		t.Errorf("Kubernetes alone: %s", got)
	}
}

// The nodes are the cluster's: tune on Kubernetes alone is warned.
func TestTuneOnKubernetesAloneWarns(t *testing.T) {
	t.Parallel()
	warned := func(res *Result) bool {
		for _, f := range res.Findings {
			if f.Severity == Warning && f.Where == "tune.profile" {
				return true
			}
		}
		return false
	}
	root := testutil.CopyExample(t, "full")
	testutil.SetYAML(t, root, specFile, []string{"shapes", "docker"}, nil)
	if warned(run(t, root)) {
		t.Fatal("warned with a kairos shape")
	}
	testutil.SetYAML(t, root, specFile, []string{"shapes", "kairos"}, nil)
	if res := run(t, root); !warned(res) {
		t.Fatalf("findings: %+v", res.Findings)
	}
}

// The chart sizes its pods: memory shares on Kubernetes alone are warned.
func TestMemorySharesOnKubernetesAloneWarn(t *testing.T) {
	t.Parallel()
	warned := func(res *Result) bool {
		for _, f := range res.Findings {
			if f.Severity == Warning && f.Where == "services" {
				return true
			}
		}
		return false
	}
	for _, shape := range []string{"kairos", "docker"} {
		root := testutil.CopyExample(t, "full")
		testutil.SetYAML(t, root, specFile, []string{"shapes", shape}, nil)
		if warned(run(t, root)) {
			t.Fatalf("warned without a %s shape", shape)
		}
	}
	root := testutil.CopyExample(t, "full")
	testutil.SetYAML(t, root, specFile, []string{"shapes", "kairos"}, nil)
	testutil.SetYAML(t, root, specFile, []string{"shapes", "docker"}, nil)
	if res := run(t, root); !warned(res) {
		t.Fatalf("findings: %+v", res.Findings)
	}
}

// A compose file that reads the one other accepted value of a rotated secret reads enough.
func TestRotationReadThroughTheAcceptedValue(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "      INTERNAL_SERVICE_SECRET_NEXT: ${INTERNAL_SERVICE_SECRET_NEXT}\n      INTERNAL_SERVICE_SECRET_PREVIOUS: ${INTERNAL_SERVICE_SECRET_PREVIOUS}\n",
		"      INTERNAL_SERVICE_SECRET_ACCEPTED: ${INTERNAL_SERVICE_SECRET_ACCEPTED}\n")
	if errs := errorsOf(run(t, root)); len(errs) > 0 {
		t.Fatal(errs)
	}
}

// A project naming a tun device alone names no primary NIC: its VMs keep their one NIC as it is.
func TestATunDeviceAloneNeedsNoPrimary(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "minimal")
	raw, err := os.ReadFile(filepath.Join(root, specFile))
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, "host:\n  interfaces:\n    vpn0: { kind: tun, reason: \"a tunnel its service opens\" }\n"...)
	if err := os.WriteFile(filepath.Join(root, specFile), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if errs := errorsOf(run(t, root)); len(errs) > 0 {
		t.Errorf("errors: %v", errs)
	}
}

// A service of the project's name has no table of its own: it would be the VM's firewall's.
func TestAServiceTableOfTheProjectsNameIsRefused(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "minimal")
	if err := os.WriteFile(filepath.Join(root, "notes.nft"), []byte("table inet notes {\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, specFile))
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, "services:\n  notes: { nftables: notes.nft }\n"...)
	if err := os.WriteFile(filepath.Join(root, specFile), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	errs := errorsOf(run(t, root))
	if !slices.ContainsFunc(errs, func(e string) bool {
		return strings.Contains(e, "services.notes.nftables: the service notes has the project's name")
	}) {
		t.Errorf("errors: %v", errs)
	}
}

// nft's lexing: a brace or a # in a string is the string's, a comment holds nothing; a name of a
// word nft has (exactly), a chain hooking the input with a drop policy is warned.
func TestNftTablesAsNftReadsThem(t *testing.T) {
	t.Parallel()
	ok := "table inet svc {\n\tset s { type ipv4_addr; comment \"a } # include\" } # a { comment\n\tchain c { type filter hook prerouting priority 0; policy accept; } # ruleset\n}\n"
	if err := CheckNftTable(ok, "svc"); err != nil {
		t.Errorf("clean: %v", err)
	}
	for text, want := range map[string]string{
		"table inet svc { comment \"x }":                          "a string is not closed",
		"table inet svc { }\ntable inet other { }":                "holds something after its table",
		"table inet svc { chain c { } ":                           "its braces do not balance",
		"table ip svc { }":                                        "does not start with",
		"table inet svc { chain c { jump x; } }\nflush ruleset\n": "holds something after its table",
		"table inet svc {\r\n}\r\n":                               "holds a carriage return",
	} {
		if err := CheckNftTable(text, "svc"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", text, err, want)
		}
	}
	if err := CheckNftTable("table inet \\\nsvc { chain c { } }\\\n", "svc"); err != nil {
		t.Errorf("a continuation: %v", err)
	}
	if !nftDropsInput("table inet svc { chain g { type filter hook ingress device \"eth0\" priority 0; policy drop; } }") {
		t.Error("ingress drop")
	}
	if !nftDropsInput("table inet svc { chain i { type filter hook input priority 0; policy drop; } }") ||
		nftDropsInput("table inet svc { chain f { type filter hook forward priority 0; policy drop; } chain i { type filter hook input priority 0; policy accept; } }") {
		t.Error("nftDropsInput")
	}
	if !spec.NftKeyword("mark") || !spec.NftKeyword("tunnel") || !spec.NftKeyword("typeof") || spec.NftKeyword("vpn") || spec.NftKeyword("Mark") || spec.NftKeyword("ingest") || spec.NftTableName.MatchString("a/b") {
		t.Error("names")
	}
}

// A compose list's fault is reported on the service that writes it, not on one extending it.
func TestAComposeListIsCheckedBeforeExtends(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, composeFile, "    profiles: [relay]\n", "    profiles: [relay]\n    extends: ui\n    links: [api]\n")
	testutil.Edit(t, root, composeFile, "  ui:\n    image: ${STOWAGE_IMAGE_UI}\n", "  ui:\n    links: api\n    image: ${STOWAGE_IMAGE_UI}\n")
	var wheres []string
	for _, f := range run(t, root).Findings {
		if strings.Contains(f.Where, ".links") {
			wheres = append(wheres, f.Where)
		}
	}
	if !slices.Equal(wheres, []string{"deploy/compose.yaml: services.ui.links"}) {
		t.Errorf("reported at %v", wheres)
	}
}

// The services' whole cores are checked against the VM's size, a vCPU a core, CPU 0's kept: over
// size.min's an error, over size.recommended's a warning, each on both sides of its bound.
func TestTheServicesCoresFitTheVM(t *testing.T) {
	t.Parallel()
	const kept = "beside the one of CPU 0, which stays the host's: its start fails"
	for _, c := range []struct {
		cpus, size string
		err, warn  bool
	}{
		{"1", "size: { min: { cpus: 2 }, recommended: { cpus: 2 } }", false, false},
		{"2", "size: { min: { cpus: 2 }, recommended: { cpus: 4 } }", true, false},
		{"3", "size: { min: { cpus: 4 }, recommended: { cpus: 4 } }", false, false},
		{"3", "size: { recommended: { cpus: 4 } }", false, false},
		{"3", "size: { recommended: { cpus: 3 } }", false, true},
		{"3", "size: { min: { memory: 2G }, recommended: { cpus: 3 } }", false, true},
		{"64", "size: { min: { memory: 2G } }", false, false},
	} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, "cpus: { percent: 50, min: 1, max: 8 }, feeds", "feeds")
		testutil.Edit(t, root, specFile, "echo: { cpus: 1, irq: on }", "echo: { cpus: "+c.cpus+", irq: on }")
		testutil.Edit(t, root, specFile, vmSizeLine, c.size)
		res := run(t, root)
		gotErr := slices.ContainsFunc(errorsOf(res), func(e string) bool { return strings.Contains(e, kept) })
		gotWarn := slices.ContainsFunc(res.Findings, func(f Finding) bool { return f.Severity == Warning && strings.Contains(f.Message, kept) })
		if gotErr != c.err || gotWarn != c.warn || len(errorsOf(res)) > 0 && !c.err {
			t.Errorf("cpus %s, %s: %+v", c.cpus, c.size, res.Findings)
		}
	}
}

// The shares' bounds on their clean side: percents together at 100 with no count beside them, and a
// share's min and max at the most cores a service is given.
func TestCoreSharesAtTheirBounds(t *testing.T) {
	t.Parallel()
	for _, e := range [][2]string{
		{"echo: { cpus: 1, irq: on }", "echo: { cpus: { percent: 50 }, irq: on }"},
		{"cpus: { percent: 50, min: 1, max: 8 }, feeds", "cpus: { percent: 50, min: 64, max: 64 }, feeds"},
	} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, e[0], e[1])
		if e[1] == "cpus: { percent: 50, min: 64, max: 64 }, feeds" {
			testutil.Edit(t, root, specFile, vmSizeLine, "size: { recommended: { memory: 8G } }")
		}
		if errs := errorsOf(run(t, root)); len(errs) > 0 {
			t.Errorf("%s: %v", e[1], errs)
		}
	}
}

// A share of the host's cores is resolved on the VM's size as the install resolves it, beside the
// fixed counts: its min, a floor over its percent, and its max, a cap under it, each on both sides
// of the VM's bound (examples/full: echo a core, api a share).
func TestACoreShareFitsTheVM(t *testing.T) {
	t.Parallel()
	const kept = "beside the one of CPU 0, which stays the host's: its start fails"
	for _, c := range []struct {
		share, size string
		err, warn   bool
	}{
		// 3 CPUs: 2 beside CPU 0's; 50 % of 2 is 1, the min 2 wins: echo's 1 and 2 are 3.
		{"{ percent: 50, min: 2 }", "size: { min: { cpus: 3 }, recommended: { cpus: 4 } }", true, false},
		// 4 CPUs: 3 beside; 50 % of 3 is 1, the min 2 wins: 3, which fits.
		{"{ percent: 50, min: 2 }", "size: { min: { cpus: 4 }, recommended: { cpus: 4 } }", false, false},
		// 4 CPUs: 3 beside; 100 % of 3 capped at 2: 3, which fits.
		{"{ percent: 100, max: 2 }", "size: { recommended: { cpus: 4 } }", false, false},
		// 3 CPUs: 2 beside; 100 % of 2 capped at 2: 3, over: a warning on recommended.
		{"{ percent: 100, max: 2 }", "size: { recommended: { cpus: 3 } }", false, true},
		// 5 CPUs: 4 beside; 75 % of 4 is 3: 4, which fits; 4 CPUs: 3 beside, 75 % of 3 is 2: 3, which fits.
		{"{ percent: 75 }", "size: { min: { cpus: 4 }, recommended: { cpus: 5 } }", false, false},
	} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, "cpus: { percent: 50, min: 1, max: 8 }, feeds", "cpus: "+c.share+", feeds")
		testutil.Edit(t, root, specFile, vmSizeLine, c.size)
		res := run(t, root)
		gotErr := slices.ContainsFunc(errorsOf(res), func(e string) bool { return strings.Contains(e, kept) })
		gotWarn := slices.ContainsFunc(res.Findings, func(f Finding) bool { return f.Severity == Warning && strings.Contains(f.Message, kept) })
		if gotErr != c.err || gotWarn != c.warn || len(errorsOf(res)) > 0 && !c.err {
			t.Errorf("cpus %s, %s: %+v", c.share, c.size, res.Findings)
		}
	}
}

// A service feeding a table's sets without the app socket (shapes.kairos.host_api) is warned: it
// has no way to feed them; one given the socket (the api, examples/full's clean control) is not.
func TestAFeederWithoutTheAppSocketIsWarned(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "vpn: { host_network: true,", "vpn: { feeds: [ingest], host_network: true,")
	want := "warning: services.vpn.feeds: vpn feeds the sets through the app socket, which shapes.kairos.host_api does not give it"
	var got []string
	for _, f := range run(t, root).Findings {
		got = append(got, f.String())
	}
	if !slices.ContainsFunc(got, func(g string) bool { return strings.HasPrefix(g, want) }) || slices.ContainsFunc(got, func(g string) bool { return strings.Contains(g, "services.api.feeds") }) {
		t.Errorf("findings: %q", got)
	}
}

// So is a feeder given the socket without the sets' routes.
func TestAFeederWithoutTheSetsRoutesIsWarned(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "host_api: { api: [status, sets] }", "host_api: { api: [status] }")
	want := "warning: services.api.feeds: api feeds the sets through the app socket, whose sets routes shapes.kairos.host_api does not give it"
	if !slices.ContainsFunc(run(t, root).Findings, func(f Finding) bool { return strings.HasPrefix(f.String(), want) }) {
		t.Errorf("findings: %v", run(t, root).Findings)
	}
}

// An L4 route may hold 443 beside a front moved off it, acme offered: the port is that route's.
func TestAnL4RouteTakes443FromAMovedFront(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "https_port: 443", "https_port: 8443")
	testutil.Edit(t, root, specFile, "port: 17443\n", "port: 443\n")
	if f := run(t, root).Findings; len(f) != 0 {
		t.Errorf("findings %v", f)
	}
}

// A route whose authentication service names the client in a header is warned of each other way to
// its upstream's port that leaves a client's own header in place: a front route that does not
// strip it (by its name, whatever its case, or a prefix; one that copies it strips it), and an L4
// route, over TCP alone. One to another port is none.
func TestACopiedHeaderAClientCanForgeIsWarned(t *testing.T) {
	t.Parallel()
	const status = "      upstream: api:9090\n      strip_headers: [X-Auth-Request-*]\n    - name: account\n"
	const echo = "port: 17007, upstream: echo:17007, address_input"
	forged := "route status reaches api:9090 too and leaves a client's own X-Auth-Request-User in place, which api:9090 reads as the authentication service's answer: list it in front.routes[4].strip_headers"
	for name, c := range map[string]struct{ old, new, want string }{
		"not stripped":         {status, strings.Replace(status, "      strip_headers: [X-Auth-Request-*]\n", "", 1), forged},
		"another stripped":     {status, strings.Replace(status, "X-Auth-Request-*", "X-Auth-Request-Email", 1), forged},
		"a longer prefix":      {status, strings.Replace(status, "X-Auth-Request-*", "X-Auth-Request-Users*", 1), forged},
		"stripped by its name": {status, strings.Replace(status, "X-Auth-Request-*", "x-auth-request-user", 1), ""},
		"another port":         {status, "      upstream: api:9091\n    - name: account\n", ""},
		"an l4 route":          {echo, "port: 17007, upstream: api:9090, address_input", "the L4 route echo reaches api:9090 too, where the front removes no header"},
		"an l4 route's other":  {echo, "port: 17007, upstream: api:9091, address_input", ""},
	} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, c.old, c.new)
		var got []string
		for _, f := range run(t, root).Findings {
			if s := f.String(); strings.Contains(s, "copy_headers") {
				got = append(got, s)
			}
		}
		// The api and account routes copy the header: each says it.
		if c.want == "" && len(got) != 0 || c.want != "" && (len(got) != 2 || !strings.Contains(got[0], "warning: front.routes[1].forward_auth.copy_headers: "+c.want) || !strings.Contains(got[1], "warning: front.routes[5].forward_auth.copy_headers: "+c.want)) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// A front route whose guard only the front holds is warned when its upstream runs on the host's
// network (host_network, or on the VM an L4 route's upstream): every container reaches it there
// directly. A guarded route to a service on the stack's network (examples/full's ops route, the
// clean control) is not.
func TestAGuardedRouteToTheHostsNetworkIsWarned(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ upstream, want string }{
		{"vpn:9090", "front.routes[3].upstream: vpn runs on the host's network, where every container of the stack reaches its port 9090 directly, at the host's gateway, past the route's basic_auth, client_auth: vpn checks who calls it itself"},
		{"echo:17007", "front.routes[3].upstream: echo runs on the VM's network (an L4 route's upstream), where"},
	} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, "      domain_input: OPS_DOMAIN\n      upstream: api:9090\n", "      domain_input: OPS_DOMAIN\n      upstream: "+c.upstream+"\n")
		var got []string
		for _, f := range run(t, root).Findings {
			got = append(got, f.String())
		}
		if !slices.ContainsFunc(got, func(g string) bool { return strings.Contains(g, "warning: "+c.want) }) {
			t.Errorf("%s: findings %q", c.upstream, got)
		}
	}
}

// An L4 route the front terminates TLS on is warned when its guards hold only through the front and
// its upstream runs on the host's network: every container reaches the plaintext port directly;
// and on Docker, a host_network upstream's plaintext port is open to whoever reaches the host.
// examples/full's echo-tls route, unguarded, is the clean control.
func TestAGuardedL4TLSRouteToTheHostsNetworkIsWarned(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ tls, upstream, want string }{
		{"tls: { domain_input: ECHO_DOMAIN, client_auth: true }", "echo:17009", "l4.routes[2].upstream: echo runs on the VM's network (an L4 route's upstream), where every container of the stack reaches its port 17009 directly, at the host's gateway, past the route's tls.client_auth: echo checks who calls it itself"},
		{"tls: { domain_input: ECHO_DOMAIN }\n      allow_input: ECHO_SOURCES", "echo:17009", "l4.routes[2].upstream: echo runs on the VM's network (an L4 route's upstream), where every container of the stack reaches its port 17009 directly, at the host's gateway, past the route's allow_input: echo checks"},
		{"tls: { domain_input: ECHO_DOMAIN }", "vpn:17010", "l4.routes[2].upstream: vpn runs on the host's network (services.vpn.host_network), where on Docker its plaintext port 17010 is open to whoever reaches the host"},
	} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, "      upstream: echo:17009\n      tls: { domain_input: ECHO_DOMAIN }", "      upstream: "+c.upstream+"\n      "+c.tls)
		var got []string
		for _, f := range run(t, root).Findings {
			got = append(got, f.String())
		}
		if !slices.ContainsFunc(got, func(g string) bool { return strings.Contains(g, "warning: "+c.want) }) {
			t.Errorf("%s: findings %q", c.tls, got)
		}
	}
	// The front filters the allowlist of such a route to a host_network service: not the warning
	// that the host's input chain leaves it open.
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "      upstream: echo:17009\n      tls: { domain_input: ECHO_DOMAIN }", "      upstream: vpn:17010\n      tls: { domain_input: ECHO_DOMAIN }\n      allow_input: ECHO_SOURCES")
	for _, f := range run(t, root).Findings {
		if strings.Contains(f.String(), "the route is open to every source there") {
			t.Errorf("finding %s", f)
		}
	}
}

// A domain input an L4 TLS route declares is asked on every install the front terminates its TLS
// on: an optional, advanced, loopback-only or docker-less one is refused; a plain one is clean.
func TestADeclaredL4TLSDomainIsAlwaysAsked(t *testing.T) {
	t.Parallel()
	for decl, bad := range map[string]bool{
		`prompt: "Echo domain" }`:                           false,
		`prompt: "Echo domain", optional: true }`:           true,
		`prompt: "Echo domain", advanced: true }`:           true,
		`prompt: "Echo domain", when: loopback }`:           true,
		`prompt: "Echo domain", shapes: [kairos] }`:         true,
		`prompt: "Echo domain", shapes: [docker] }`:         true,
		`prompt: "Echo domain", shapes: [docker, kairos] }`: false,
	} {
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, "  - { key: ECHO_SOURCES,", "  - { key: ECHO_DOMAIN, "+decl+"\n  - { key: ECHO_SOURCES,")
		res := run(t, root)
		got := slices.ContainsFunc(errorsOf(res), func(e string) bool {
			return strings.Contains(e, "l4.routes[2].tls.domain_input: ECHO_DOMAIN must be asked on every install the front terminates the route's TLS on")
		})
		if got != bad {
			t.Errorf("%s: errors %q", decl, errorsOf(res))
		}
	}
}

// A VM of a project without a database still keeps its data volumes: without a backup, warned.
func TestAVMsDataVolumesWithoutABackupAreWarned(t *testing.T) {
	t.Parallel()
	full := filepath.Join(testutil.RepoRoot(t), "examples", "full")
	kairos := "  docker: {}\n  kairos:\n    base: " + testutil.KairosPin(t, full, "base") + "\n    kairos_init: " + testutil.KairosPin(t, full, "kairos_init") + "\n    disk_formats: [qcow2]\n"
	const want = "the VM keeps its data volumes locally and no backup is declared (volumes-age-rclone archives them)"
	for _, backup := range []bool{true, false} {
		root := testutil.CopyExample(t, "stateless")
		testutil.Edit(t, root, specFile, "  docker: {}\n", kairos)
		testutil.Edit(t, root, specFile, "upstream: server:8080", "upstream: server:8090")
		testutil.Edit(t, root, specFile, "gpu: { image: server-gpu, gpu: true }", "gpu: { image: server-gpu }") // no GPU where kairos runs it
		if !backup {
			testutil.Edit(t, root, specFile, "backup: { provider: volumes-age-rclone, volumes: [state] }", "")
		}
		res := run(t, root)
		if errs := errorsOf(res); len(errs) > 0 {
			t.Fatalf("errors:\n%s", strings.Join(errs, "\n"))
		}
		warned := slices.ContainsFunc(res.Findings, func(f Finding) bool { return strings.Contains(f.Message, want) })
		if warned == backup {
			t.Errorf("backup %v: findings %+v", backup, res.Findings)
		}
	}
}

// TestAuditAllowNotice: lint warns of an allowance expired, and of one ending within the notice,
// on both sides of each boundary; an artifact a disk names is refused (a disk's findings are its
// bundle's), an image key and "*" are not.
func TestAuditAllowNotice(t *testing.T) {
	t.Parallel()
	// now is 2026-10-08 12:00 UTC: an allowance holds through its last day; the notice is 30 days.
	for _, c := range []struct{ expires, want string }{
		{"2026-10-07", "expired on 2026-10-07"},
		{"2026-10-08", "expires on 2026-10-08, within 30 days"},
		{"2026-11-06", "expires on 2026-11-06, within 30 days"},
		{"2026-11-07", ""},
	} {
		root := testutil.CopyExample(t, "full")
		testutil.Write(t, root, "audit-allow.yaml", testutil.Allowance)
		testutil.Edit(t, root, "audit-allow.yaml", "expires: 2027-01-31", "expires: "+c.expires)
		res, err := Run(root, filepath.Join(root, specFile), now)
		if err != nil {
			t.Fatal(err)
		}
		var warns []string
		for _, f := range res.Findings {
			if f.Severity == Warning && f.Where == "audit.allow" {
				warns = append(warns, f.String())
			}
		}
		switch {
		case c.want == "" && len(warns) > 0:
			t.Errorf("%s: warned %q", c.expires, warns)
		case c.want != "" && (len(warns) != 1 || !strings.Contains(warns[0], "allowance GO-0000-0001 in os (package example.com/fixture) (path /usr/bin/fixture) "+c.want)):
			t.Errorf("%s: %q, want %q", c.expires, warns, c.want)
		}
		if errs := errorsOf(res); len(errs) > 0 {
			t.Errorf("%s: %q", c.expires, errs)
		}
	}
	for art, ok := range map[string]bool{"disk-raw": false, "disk": false, "release": false, "api": true, "\"*\"": true, "front": true, "chown": true, "backup": true, "audit": true} {
		root := testutil.CopyExample(t, "full")
		testutil.Write(t, root, "audit-allow.yaml", testutil.Allowance)
		testutil.Edit(t, root, "audit-allow.yaml", "artifact: os", "artifact: "+art)
		res, err := Run(root, filepath.Join(root, specFile), now)
		if err != nil {
			t.Fatal(err)
		}
		if errs := errorsOf(res); (len(errs) == 0) != ok {
			t.Errorf("artifact %s: %q", art, errs)
		}
	}
}

// An untracked file through a symbolic link is refused (a copy or a digest would read another
// file than the build), and so is one git records; the same file ignored by git is clean.
func TestUntrackedIsAFileGitDoesNotRecord(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Write(t, root, "server/real.bin", "x")
	if err := os.Symlink("real.bin", filepath.Join(root, "server", "vendor")); err != nil {
		t.Fatal(err)
	}
	if errs := strings.Join(errorsOf(run(t, root)), "\n"); !strings.Contains(errs, "images.api.untracked[0].path: server/vendor/codec.bin: server/vendor is a symbolic link: name the file itself") {
		t.Fatalf("a link:\n%s", errs)
	}
	// The repository above the project, so the build's context holds no .git.
	repo := t.TempDir()
	root = filepath.Join(repo, "atlas")
	if err := os.Rename(testutil.CopyExample(t, "full"), root); err != nil {
		t.Fatal(err)
	}
	testutil.Write(t, root, "server/vendor/codec.bin", "made elsewhere")
	testutil.GitRepo(t, repo)
	if errs := errorsOf(run(t, root)); len(errs) != 0 {
		t.Fatalf("ignored by git: %q", errs)
	}
	testutil.Git(t, root, "add", "-f", "server/vendor/codec.bin")
	if errs := strings.Join(errorsOf(run(t, root)), "\n"); !strings.Contains(errs, "images.api.untracked[0].path: git records server/vendor/codec.bin") {
		t.Fatalf("recorded by git:\n%s", errs)
	}
}

// A reset volume the compose file does not declare is reported once, as a data volume.
func TestAResetVolumeMissingFromComposeIsReportedOnce(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, specFile, "spool:    { uid: 65532 }", "spool:    { uid: 65532 }\n    cache:    { uid: 1 }")
	testutil.Edit(t, root, specFile, "reset: [postgres, spool]", "reset: [postgres, spool, cache]")
	var got []string
	for _, e := range errorsOf(run(t, root)) {
		if strings.Contains(e, `"cache"`) {
			got = append(got, e)
		}
	}
	if len(got) != 1 || !strings.Contains(got[0], `data.volumes.cache: "cache" is not a volume deploy/compose.yaml declares: data volumes are the compose file's`) {
		t.Fatalf("errors: %q", got)
	}
}

// opentofu.dir reached through a symbolic link is refused: the package never takes a file from
// outside the project.
func TestOpenTofuDirThroughALinkIsRefused(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	outside := t.TempDir()
	if err := os.Rename(filepath.Join(root, "deploy/opentofu"), filepath.Join(outside, "opentofu")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "opentofu"), filepath.Join(root, "deploy/opentofu")); err != nil {
		t.Fatal(err)
	}
	res, err := Run(root, filepath.Join(root, "stowage.yaml"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(res.Findings, func(f Finding) bool {
		return f.Severity == Error && f.Where == "opentofu.dir" && strings.Contains(f.Message, "deploy/opentofu goes through a symbolic link")
	}) {
		t.Errorf("findings: %+v", res.Findings)
	}
}

// A relative link to a file the package holds lints clean (it is packaged as a copy); one to an
// absolute path is refused.
func TestOpenTofuDirLinks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ target, want string }{
		{"main.tf", ""},
		{"/etc/hostname", "docker/shared.tf: a symbolic link to an absolute path"},
	} {
		root := testutil.CopyExample(t, "full")
		if err := os.Symlink(tc.target, filepath.Join(root, "deploy/opentofu/docker/shared.tf")); err != nil {
			t.Fatal(err)
		}
		res, err := Run(root, filepath.Join(root, "stowage.yaml"), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		refused := slices.ContainsFunc(res.Findings, func(f Finding) bool {
			return f.Severity == Error && f.Where == "opentofu.dir" && tc.want != "" && strings.Contains(f.Message, tc.want)
		})
		errs := slices.ContainsFunc(res.Findings, func(f Finding) bool { return f.Severity == Error })
		if (tc.want == "" && errs) || (tc.want != "" && !refused) {
			t.Errorf("%s: findings %+v", tc.target, res.Findings)
		}
	}
}

// pubPEM is a fresh public key of k's kind, as a PEM PUBLIC KEY block.
func pubPEM(t *testing.T, k string) string {
	t.Helper()
	var pub any
	switch k {
	case "P-256", "P-384", "P-521":
		c := map[string]elliptic.Curve{"P-256": elliptic.P256(), "P-384": elliptic.P384(), "P-521": elliptic.P521()}[k]
		priv, err := ecdsa.GenerateKey(c, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		pub = &priv.PublicKey
	case "ed25519":
		p, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		pub = p
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// A release key's curve: P-384 and P-521 pass, a P-256 key is warned about (never refused: it still
// verifies), naming a P-384 key to add, or, with a stronger key listed beside it, to sign with that too;
// a key on no curve a release key may be on is refused, naming them.
func TestAReleaseKeysCurve(t *testing.T) {
	t.Parallel()
	const p256 = "is a P-256 key: "
	for _, c := range []struct {
		keys       []string
		warn, fail string
	}{
		{[]string{"P-384"}, "", ""},
		{[]string{"P-521"}, "", ""},
		{[]string{"P-256"}, "warning: signing.public_keys[0]: keys/k0.pub " + p256 + "add a P-384 key beside it, in signing.keys and signing.public_keys, so both sign", ""},
		{[]string{"P-384", "P-256"}, "warning: signing.public_keys[1]: keys/k1.pub " + p256 + "sign with the stronger key listed beside it too (signing.keys)", ""},
		{[]string{"P-256", "P-521"}, "warning: signing.public_keys[0]: keys/k0.pub " + p256 + "sign with the stronger key listed beside it too (signing.keys)", ""},
		{[]string{"P-256", "workflow"}, "warning: signing.public_keys[0]: keys/k0.pub " + p256 + "the release workflow (cosign-keyless) signs beside it, then drop this one from both", ""},
		{[]string{"ed25519"}, "", "signing.public_keys[0]: keys/k0.pub is not an ECDSA key on P-384, P-521 or P-256"},
	} {
		root := testutil.CopyExample(t, "full")
		var names []string
		for i, k := range c.keys {
			if k == "workflow" {
				testutil.Edit(t, root, specFile, "signing:\n", `signing:
  - { provider: cosign-keyless, issuer: https://token.actions.githubusercontent.com, repository: acme/hello, repository_id: 101, owner_id: 7, workflow: release.yml, tag: "v{v}" }
`)
				continue
			}
			n := fmt.Sprintf("keys/k%d.pub", i)
			testutil.Write(t, root, n, pubPEM(t, k))
			names = append(names, n)
		}
		testutil.Edit(t, root, specFile, "public_keys: [keys/release-2026.pub]", "public_keys: ["+strings.Join(names, ", ")+"]")
		res := run(t, root)
		errs := errorsOf(res)
		var warns []string
		for _, f := range res.Findings {
			if f.Severity != Error && strings.Contains(f.String(), "public_keys") {
				warns = append(warns, f.String())
			}
		}
		switch {
		case c.fail == "" && len(errs) > 0:
			t.Errorf("%v refused: %q", c.keys, errs)
		case c.fail != "" && !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, c.fail) }):
			t.Errorf("%v: no %q in %q", c.keys, c.fail, errs)
		case c.warn == "" && len(warns) > 0:
			t.Errorf("%v warned: %q", c.keys, warns)
		case c.warn != "" && (len(warns) != 1 || !strings.HasPrefix(warns[0], c.warn)):
			t.Errorf("%v: want one %q, got %q", c.keys, c.warn, warns)
		}
	}
}

// Services that set logging: unalike are warned where Stowage adds a front, which then logs with
// the daemon's default; alike (an extends base's merged as compose merges it), or without a front,
// they are not.
func TestUnalikeLoggingWarns(t *testing.T) {
	t.Parallel()
	const journald = "    logging: { driver: journald, options: { tag: \"{{.Name}}\" } }\n"
	full := testutil.CopyExample(t, "full")
	testutil.Edit(t, full, composeFile, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    image: ${STOWAGE_IMAGE_API}\n    logging: { driver: journald }\n")
	want := "deploy/compose.yaml: services log differently (api: journald; echo, echo-check, ingest, postgres, relay, ui, vpn: the daemon's default): the front Stowage adds logs with the daemon's default; give every service the same logging: to have the front log with them"
	if !slices.ContainsFunc(run(t, full).Findings, func(f Finding) bool { return f.Severity == Warning && f.String() == "warning: "+want }) {
		t.Fatalf("findings: %+v", run(t, full).Findings)
	}

	minimal := func(t *testing.T, api, web string) []Finding {
		t.Helper()
		root := testutil.CopyExample(t, "minimal")
		testutil.Edit(t, root, composeFile, "  postgres:\n    image: ${STOWAGE_IMAGE_POSTGRES}\n", "  postgres:\n    image: ${STOWAGE_IMAGE_POSTGRES}\n"+journald)
		testutil.Edit(t, root, composeFile, "  api:\n    image: ${STOWAGE_IMAGE_API}\n", "  api:\n    image: ${STOWAGE_IMAGE_API}\n"+api)
		testutil.Edit(t, root, composeFile, "  web:\n    image: ${STOWAGE_IMAGE_WEB}\n", "  web:\n    image: ${STOWAGE_IMAGE_WEB}\n"+web)
		var out []Finding
		for _, f := range run(t, root).Findings {
			if strings.Contains(f.Message, "log differently") {
				out = append(out, f)
			}
		}
		return out
	}
	for _, tc := range []struct {
		name, api, web string
		warned         bool
	}{
		{"all alike", journald, journald, false},
		{"inherited", journald, "    extends: api\n", false},
		{"inherited, options merged alike", journald, "    extends: api\n    logging: { options: { tag: \"{{.Name}}\" } }\n", false},
		{"inherited, an option of its own", journald, "    extends: api\n    logging: { options: { mode: non-blocking } }\n", true},
		{"inherited, another driver", journald, "    extends: api\n    logging: { driver: local }\n", true},
		{"another option", journald, "    logging: { driver: journald, options: { tag: web } }\n", true},
		{"one sets none", journald, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := minimal(t, tc.api, tc.web); (len(got) > 0) != tc.warned {
				t.Fatalf("warned %v, want %v: %+v", got, tc.warned, got)
			}
		})
	}

	stateless := testutil.CopyExample(t, "stateless")
	testutil.Edit(t, stateless, composeFile, "  server:\n", "  side:\n    image: ${STOWAGE_IMAGE_SERVER}\n  server:\n    logging: { driver: journald }\n")
	for _, f := range run(t, stateless).Findings {
		if strings.Contains(f.Message, "log differently") {
			t.Fatalf("warned without a front: %v", f)
		}
	}
}

// mergeLogging merges a service's logging over its extends base's as compose does.
func TestMergeLogging(t *testing.T) {
	t.Parallel()
	base := map[string]any{"driver": "journald", "options": map[string]any{"tag": "b", "mode": "blocking"}}
	for _, tc := range []struct {
		name string
		own  any
		want string
	}{
		{"none of its own", nil, "journald (mode=blocking, tag=b)"},
		{"options over the base's", map[string]any{"options": map[string]any{"tag": "o"}}, "journald (mode=blocking, tag=o)"},
		{"the same driver", map[string]any{"driver": "journald", "options": map[string]any{"max-size": "1m"}}, "journald (max-size=1m, mode=blocking, tag=b)"},
		{"another driver", map[string]any{"driver": "local", "options": map[string]any{"max-size": "1m"}}, "local (max-size=1m)"},
	} {
		if got := loggingText(mergeLogging(tc.own, base)); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
	if got := mergeLogging(map[string]any{"driver": "local"}, nil); loggingText(got) != "local" {
		t.Errorf("no base: %v", got)
	}
}

// The primary may be an uplink beside another; uplinks without a kairos shape are warned of.
func TestUplinksDeclared(t *testing.T) {
	const host = "\nhost:\n  interfaces:\n    wan: { primary: true, reason: r }\n    lte: { reason: r }\n  uplinks: { order: [wan, lte] }\n"
	for name, warned := range map[string]bool{"minimal": false, "stateless": true} {
		root := testutil.CopyExample(t, name)
		sp := filepath.Join(root, "stowage.yaml")
		raw, err := os.ReadFile(sp)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sp, append(raw, host...), 0o644); err != nil {
			t.Fatal(err)
		}
		res := run(t, root)
		got := slices.ContainsFunc(res.Findings, func(f Finding) bool {
			return strings.Contains(f.String(), "warning: host.uplinks: only the VM's uplinks are Stowage's")
		})
		if errs := errorsOf(res); len(errs) > 0 || got != warned {
			t.Errorf("%s: warned %t, want %t; %v", name, got, warned, errs)
		}
	}
}

// A radio is an uplink beside a wired primary, given its network by one service of the stack, on the
// host's system bus under the uid declared: every way around it is refused, and that service is not
// warned of the bus.
func TestRadios(t *testing.T) {
	t.Parallel()
	const nic, air, cell = "    lan: { primary: true, reason: r }\n", "    air: { kind: wifi, reason: r }\n", "    cell: { kind: wwan, reason: r }\n"
	const app, order = "    app: { service: web, uid: 10001 }\n", "    order: [air]\n"
	const user, bus = "    user: \"10001:10001\"\n", "    volumes: [\"/run/dbus/system_bus_socket:/run/dbus/system_bus_socket\"]\n"
	for name, c := range map[string]struct{ nics, uplinks, compose, want string }{
		"clean":                  {nic + air, order + app, user + bus, ""},
		"both radios":            {nic + air + cell, "    order: [lan, air, cell]\n" + app, user + bus, ""},
		"a uid alone":            {nic + air, order + app, "    user: 10001\n" + bus, ""},
		"no app":                 {nic + air, order, user + bus, "host.uplinks.app: is missing: air is a radio"},
		"an app without a radio": {nic + "    wan: { reason: r }\n", "    order: [wan]\n" + app, user + bus, "host.uplinks.app: no interface is a radio"},
		"no such service":        {nic + air, order + "    app: { service: none, uid: 10001 }\n", user + bus, `host.uplinks.app.service: "none" is not a service`},
		"the lowest uid":         {nic + air, order + "    app: { service: web, uid: 10000 }\n", "    user: \"10000\"\n" + bus, ""},
		"a uid below":            {nic + air, order + "    app: { service: web, uid: 9999 }\n", "    user: \"9999\"\n" + bus, "host.uplinks.app.uid: 9999: 10000 to 59999"},
		"the highest uid":        {nic + air, order + "    app: { service: web, uid: 59999 }\n", "    user: \"59999\"\n" + bus, ""},
		"a uid above":            {nic + air, order + "    app: { service: web, uid: 60000 }\n", "    user: \"60000\"\n" + bus, "host.uplinks.app.uid: 60000: 10000 to 59999"},
		"root":                   {nic + air, order + app, bus, `host.uplinks.app.uid: 10001 is not the user web runs as (its user: in the compose file is "")`},
		"another user":           {nic + air, order + app, "    user: \"100010\"\n" + bus, "host.uplinks.app.uid: 10001 is not the user web runs as"},
		"no bus":                 {nic + air, order + app, user, "host.uplinks.app.service: web does not mount the host's system bus"},
		"a radio no uplink":      {nic + air + "    wan: { reason: r }\n", "    order: [wan]\n" + app, user + bus, "host.interfaces.air.kind: wifi: a radio is an uplink: list air in host.uplinks.order"},
		"a modem link's name":    {"    pppoe: { primary: true, reason: r }\n" + cell, "    order: [cell]\n" + app, user + bus, "host.interfaces.pppoe: pppoe is a name a modem's link may have (ppp*)"},
		"a tun device's":         {nic + cell + "    ts: { kind: tun, device: pppvpn, reason: r }\n", "    order: [cell]\n" + app, user + bus, "host.interfaces.ts: pppvpn is a name a modem's link may have"},
		"that name without one":  {"    pppoe: { primary: true, reason: r }\n" + air, order + app, user + bus, ""},
		"two of a kind":          {nic + air + "    sky: { kind: wifi, reason: r }\n", "    order: [air, sky]\n" + app, user + bus, "host.interfaces.sky.kind: air is the wifi radio"},
		"a primary radio":        {nic + "    air: { kind: wifi, primary: true, reason: r }\n", order + app, user + bus, "host.interfaces.air.primary: a radio is not"},
		"an optional radio":      {nic + "    air: { kind: wifi, optional: true, reason: r }\n", order + app, user + bus, "host.interfaces.air.optional: a NIC's"},
		"a radio's device":       {nic + "    air: { kind: wifi, device: wlp3s0, reason: r }\n", order + app, user + bus, "host.interfaces.air.device: a tun role's"},
		"a radio's MTU":          {nic + "    air: { kind: wifi, mtu: 1400, reason: r }\n", order + app, user + bus, "host.interfaces.air.mtu: networkd's"},
		"a radio's ethtool":      {nic + "    air: { kind: wifi, ethtool: { eee: off }, reason: r }\n", order + app, user + bus, "host.interfaces.air.ethtool: a wired NIC's"},
		"a radio beside no NIC":  {air, order + app, user + bus, "host.interfaces: a radio beside no NIC"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := testutil.CopyExample(t, "minimal")
			sp := filepath.Join(root, specFile)
			raw, err := os.ReadFile(sp)
			if err == nil {
				err = os.WriteFile(sp, append(raw, "\nhost:\n  interfaces:\n"+c.nics+"  uplinks:\n"+c.uplinks...), 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
			testutil.Edit(t, root, composeFile, "  web:\n", "  web:\n"+c.compose)
			res := run(t, root)
			errs := errorsOf(res)
			if c.want == "" {
				if len(errs) > 0 || slices.ContainsFunc(res.Findings, func(f Finding) bool { return strings.Contains(f.String(), "system bus") }) {
					t.Errorf("%v", res.Findings)
				}
			} else if !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, c.want) }) {
				t.Errorf("no %q in %q", c.want, errs)
			}
		})
	}
}

// With a radio the VM holds the front's ports off it, so the front's network is one the hold judges, as with
// front.interfaces; without one, any is left to the project.
func TestARadioHoldsTheFrontsNetwork(t *testing.T) {
	t.Parallel()
	for nics, want := range map[string]bool{
		"    lan: { primary: true, reason: r }\n    air: { kind: wifi, reason: r }\n  uplinks: { order: [air], app: { service: web, uid: 10001 } }\n": true,
		"    lan: { primary: true, reason: r }\n    air: { reason: r }\n  uplinks: { order: [air] }\n":                                                false,
	} {
		root := testutil.CopyExample(t, "minimal")
		for file, add := range map[string]string{specFile: "\nhost:\n  interfaces:\n" + nics, composeFile: "\nnetworks:\n  default: { driver: macvlan }\n"} {
			raw, err := os.ReadFile(filepath.Join(root, file))
			if err == nil {
				err = os.WriteFile(filepath.Join(root, file), append(raw, add...), 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		errs := errorsOf(run(t, root))
		if got := slices.ContainsFunc(errs, func(e string) bool {
			return strings.Contains(e, "the front is on it while host.interfaces.air holds its ports")
		}); got != want {
			t.Errorf("a radio %t: refused %t: %q", want, got, errs)
		}
	}
}

// A bridge joins wired NICs that have no other part, at a private address of its own, its pool inside
// its subnet: every other is refused, at the key that says it.
func TestBridges(t *testing.T) {
	t.Parallel()
	const nics = "    wan: { primary: true, reason: r }\n    port1: { reason: r }\n    port2: { optional: true, reason: r }\n"
	const lan = "    lan: { kind: bridge, members: [port1, port2], address: 192.168.77.1/24, dhcp: { pool: 192.168.77.100-192.168.77.199 }, forward: [wan], reason: r }\n"
	with := func(old, new string) string {
		if strings.Count(nics+lan, old) != 1 {
			t.Fatalf("%q is not there once", old)
		}
		return strings.Replace(nics+lan, old, new, 1)
	}
	for name, c := range map[string]struct{ host, want string }{
		"clean":                     {nics + lan, ""},
		"no DHCP":                   {with("dhcp: { pool: 192.168.77.100-192.168.77.199 }, ", ""), ""},
		"a lease time":              {with("77.199 }", "77.199, lease: 1h }"), ""},
		"a member's ethtool":        {with("port1: { ", "port1: { ethtool: { eee: \"off\" }, "), ""},
		"no members":                {with("members: [port1, port2], ", ""), "host.interfaces.lan.members: is empty"},
		"an undeclared member":      {with("[port1, port2]", "[port1, port3]"), `host.interfaces.lan.members[1]: "port3" is not one of host.interfaces`},
		"a member twice":            {with("[port1, port2]", "[port1, port1]"), "host.interfaces.lan.members[1]: port1 is given twice"},
		"the primary a member":      {with("[port1, port2]", "[port1, wan]"), "host.interfaces.lan.members[1]: wan is the primary NIC"},
		"a tun device a member":     {with("[port1, port2]", "[port1, ts]") + "    ts: { kind: tun, reason: r }\n", "host.interfaces.lan.members[1]: ts is a tun"},
		"itself a member":           {with("[port1, port2]", "[port1, lan]"), "host.interfaces.lan.members[1]: lan is a bridge"},
		"an uplink a member":        {nics + lan + "  uplinks: { order: [port1] }\n", "host.interfaces.lan.members[0]: port1 is an uplink"},
		"a member of two":           {nics + lan + "    lab: { kind: bridge, members: [port2], address: 10.9.0.1/24, reason: r }\n", "host.interfaces.lan.members[1]: port2 is in host.interfaces.lab already"},
		"a member's MTU":            {with("port1: { ", "port1: { mtu: 1500, "), "host.interfaces.lan.members[0]: port1 has an MTU or routing"},
		"a member's routes":         {with("port1: { ", "port1: { routes: [{ Destination: 10.1.0.0/16 }], "), "host.interfaces.lan.members[0]: port1 has an MTU or routing"},
		"a member's forward":        {with("port1: { ", "port1: { forward: [wan], "), "host.interfaces.lan.members[0]: port1 has a forward of its own"},
		"a member forwarded to":     {with("wan: { ", "wan: { forward: [port2], "), "host.interfaces.lan.members[1]: port2 is named by host.interfaces.wan.forward"},
		"a bridge an uplink":        {nics + lan + "  uplinks: { order: [lan] }\n", "host.uplinks.order[0]: lan is a bridge"},
		"a primary bridge":          {with("kind: bridge, ", "kind: bridge, primary: true, "), "host.interfaces.lan.primary: a bridge is not"},
		"an optional bridge":        {with("kind: bridge, ", "kind: bridge, optional: true, "), "host.interfaces.lan.optional: a NIC's"},
		"a bridge's MTU":            {with("kind: bridge, ", "kind: bridge, mtu: 1500, "), "host.interfaces.lan.mtu: a bridge has"},
		"a bridge's routes":         {with("kind: bridge, ", "kind: bridge, routes: [{ Destination: 10.1.0.0/16 }], "), "host.interfaces.lan.routes: a bridge has"},
		"a bridge's rules":          {with("kind: bridge, ", "kind: bridge, routing_policy_rules: [{ Table: \"7\" }], "), "host.interfaces.lan.routing_policy_rules: a bridge has"},
		"a bridge's device":         {with("kind: bridge, ", "kind: bridge, device: br1, "), "host.interfaces.lan.device: a tun role's"},
		"a bridge's ethtool":        {with("kind: bridge, ", "kind: bridge, ethtool: { eee: \"off\" }, "), "host.interfaces.lan.ethtool: a wired NIC's"},
		"no address":                {with("address: 192.168.77.1/24, ", ""), "host.interfaces.lan.address: give the bridge its address"},
		"a public address":          {with("192.168.77.1/24", "192.0.2.1/24"), "host.interfaces.lan.address: 192.0.2.1 is not a private address"},
		"two bridges of one subnet": {nics + lan + "    zone: { kind: bridge, members: [port3], address: 192.168.77.9/25, reason: r }\n    port3: { reason: r }\n", "host.interfaces.zone.address: 192.168.77.0/25 overlaps lan's 192.168.77.0/24"},
		"no pool":                   {with("pool: 192.168.77.100-192.168.77.199", ""), "host.interfaces.lan.dhcp"},
		"a pool outside":            {with("77.199", "78.199"), "host.interfaces.lan.dhcp.pool: 192.168.77.100-192.168.78.199: outside the subnet"},
		"a short lease":             {with("77.199 }", "77.199, lease: 1m }"), "host.interfaces.lan.dhcp.lease: \"1m\""},
		"a NIC's members":           {with("wan: { ", "wan: { members: [port1], "), "host.interfaces.wan.members: a bridge's"},
		"a NIC's address":           {with("wan: { ", "wan: { address: 10.1.0.1/24, "), "host.interfaces.wan.address: a bridge's"},
		"a NIC's DHCP server":       {with("wan: { ", "wan: { dhcp: { pool: 10.1.0.2-10.1.0.3 }, "), "host.interfaces.wan.dhcp: a bridge's"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := testutil.CopyExample(t, "minimal")
			sp := filepath.Join(root, specFile)
			raw, err := os.ReadFile(sp)
			if err == nil {
				err = os.WriteFile(sp, append(raw, "\nhost:\n  interfaces:\n"+c.host...), 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
			errs := errorsOf(run(t, root))
			if c.want == "" && len(errs) > 0 || c.want != "" && !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, c.want) }) {
				t.Errorf("want %q in %q", c.want, errs)
			}
		})
	}
}

// A port of a bridge is named by nothing that looks for an interface, which sees the bridge alone; and
// a project without a VM has no bridge.
func TestABridgesPlace(t *testing.T) {
	t.Parallel()
	const host = "\nhost:\n  interfaces:\n    wan: { primary: true, reason: r }\n    port1: { reason: r }\n    lan: { kind: bridge, members: [port1], address: 192.168.77.1/24, reason: r }\n"
	for _, c := range []struct{ example, old, new, want string }{
		{"minimal", "  portal: app\n", "  portal: app\n  interfaces: [lan]\n", ""},
		{"minimal", "  portal: app\n", "  portal: app\n  interfaces: [port1]\n", "host.interfaces.lan.members[0]: port1 is named by front.interfaces"},
		{"stateless", "  docker: {}\n", "  docker: {}\n", "host.interfaces.lan.kind: a bridge is the VM's"},
	} {
		root := testutil.CopyExample(t, c.example)
		if c.old != c.new {
			testutil.Edit(t, root, specFile, c.old, c.new)
		}
		sp := filepath.Join(root, specFile)
		raw, err := os.ReadFile(sp)
		if err == nil {
			err = os.WriteFile(sp, append(raw, host...), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
		errs := errorsOf(run(t, root))
		if c.want == "" && len(errs) > 0 || c.want != "" && !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, c.want) }) {
			t.Errorf("%s: want %q in %q", c.example, c.want, errs)
		}
	}
}

// A hook on a network the compose file declares, or the default one named, and an alias of a front's
// domain on another network, where the front is not, are clean; without a shape that has compose
// networks the key is said to change nothing.
func TestTheHooksNetworkAndTheFrontsAliases(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ hook, networks, alias string }{
		"a declared network":     {hook: "data", networks: "  data: {}\n"},
		"declared without a map": {hook: "data", networks: "  data:\n"},
		"default":                {hook: "default"},
		"an alias elsewhere":     {networks: "  data: {}\n", alias: `{ default: { aliases: [ui.internal, "${API_URL_HOST:-ui}", "auth.${API_DOMAIN}", "${API_DOMAIN}.internal", "${API_DOMAIN:+ui}", "$API_DOMAIN-ui"] }, data: { aliases: ["${ECHO_DOMAIN}"] } }`},
	} {
		root := testutil.CopyExample(t, "full")
		if c.hook != "" {
			testutil.Edit(t, root, specFile, "    cmd: [provision.py]\n", "    cmd: [provision.py]\n    network: "+c.hook+"\n")
		}
		if c.networks != "" {
			testutil.Edit(t, root, composeFile, "\nvolumes:\n", "\nnetworks:\n"+c.networks+"\nvolumes:\n")
		}
		if c.alias != "" {
			testutil.Edit(t, root, composeFile, "  ui:\n", "  ui:\n    networks: "+c.alias+"\n")
		}
		if errs := errorsOf(run(t, root)); len(errs) > 0 {
			t.Errorf("%s: %q", name, errs)
		}
	}
	// An alias clashes where the front takes the name, and only there (spec.FrontNames).
	docker := spec.Shapes{Docker: &spec.DockerShape{}}
	tls := func(p int) []spec.L4Route {
		return []spec.L4Route{{Name: "db", Port: p, TLS: &spec.L4TLS{DomainInput: "D"}}}
	}
	for name, c := range map[string]struct {
		front  spec.Front
		l4     []spec.L4Route
		shapes spec.Shapes
		want   bool
	}{
		"a route in a TLS mode":      {front: spec.Front{TLSModes: []string{"none", "byo"}, Routes: []spec.Route{{DomainInput: "D"}}}, shapes: docker, want: true},
		"loopback alone":             {front: spec.Front{TLSModes: []string{"none"}, Routes: []spec.Route{{DomainInput: "D"}}}, shapes: docker},
		"no front":                   {front: spec.Front{TLSModes: []string{"byo"}, Routes: []spec.Route{{DomainInput: "D"}}}, shapes: spec.Shapes{Kubernetes: &spec.K8sShape{}}},
		"an L4 domain":               {front: spec.Front{TLSModes: []string{"byo"}}, l4: tls(5432), shapes: docker, want: true},
		"its port the front's":       {front: spec.Front{TLSModes: []string{"byo"}}, l4: tls(20000), shapes: docker},
		"its port 443":               {front: spec.Front{TLSModes: []string{"byo"}, HTTPSPort: 8443}, l4: tls(443), shapes: docker},
		"the public port, not acme":  {front: spec.Front{TLSModes: []string{"byo"}, HTTPSPort: 8443}, l4: tls(8443), shapes: docker},
		"the public port, with acme": {front: spec.Front{TLSModes: []string{"byo", "acme"}, HTTPSPort: 8443}, l4: tls(8443), shapes: docker, want: true},
		"a passed-through route's":   {front: spec.Front{TLSModes: []string{"byo"}}, l4: append(tls(5432), spec.L4Route{Name: "raw", Port: 5433, AddressInput: "D"}), shapes: docker},
	} {
		l := &linter{s: &spec.Spec{Front: c.front, L4: spec.L4{Routes: c.l4}, Shapes: c.shapes}, compose: &Compose{Services: map[string]Service{
			"db": {Networks: map[string]any{"default": map[string]any{"aliases": []any{"${D}"}}}}}}}
		if l.frontAliases(); (len(l.findings) == 1) != c.want {
			t.Errorf("%s: %v", name, l.findings)
		}
	}
	l := &linter{s: &spec.Spec{Shapes: spec.Shapes{Kubernetes: &spec.K8sShape{}}}}
	l.hookNetwork("data")
	if len(l.findings) != 1 || l.findings[0].Severity == Error || !strings.Contains(l.findings[0].String(), "it changes nothing") {
		t.Errorf("Kubernetes alone: %v", l.findings)
	}
}
