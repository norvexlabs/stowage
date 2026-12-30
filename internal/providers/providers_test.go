package providers

import (
	"slices"
	"strings"
	"testing"

	"github.com/norvexlabs/stowage/internal/spec"
)

var images = map[string]spec.Image{"api": {Context: ".", Dockerfile: "Dockerfile"}}

func prov(name string, kv ...any) spec.Provider {
	p := spec.Provider{Name: name, Config: map[string]any{}}
	for i := 0; i+1 < len(kv); i += 2 {
		p.Config[kv[i].(string)] = kv[i+1]
	}
	return p
}

// check runs fn and asserts it fails with want, or succeeds when want is "".
func check(t *testing.T, name string, err error, want string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Errorf("%s: unexpected error %v", name, err)
	case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
		t.Errorf("%s: error %v, want %q", name, err, want)
	}
}

func TestRegistryAuth(t *testing.T) {
	check(t, "token", RegistryAuth(prov("token", "user", "u", "token_env", "T"), true), "")
	check(t, "token no user", RegistryAuth(prov("token", "token_env", "T"), false), "user is required")
	check(t, "token env", RegistryAuth(prov("token", "user", "u", "token_env", "t"), false), "token_env")
	check(t, "docker-config", RegistryAuth(prov("docker-config"), true), "")
	check(t, "none pull", RegistryAuth(prov("none"), false), "")
	check(t, "none push", RegistryAuth(prov("none"), true), "publishing needs credentials")
	check(t, "missing", RegistryAuth(spec.Provider{}, false), "provider is required")
	check(t, "mtls", RegistryAuth(prov("mtls"), true), "unknown provider")
	check(t, "unknown key", RegistryAuth(prov("token", "user", "u", "token_env", "T", "cert", "x"), true), "cert")
}

func TestSigning(t *testing.T) {
	check(t, "off", Signing(nil), "")
	p := prov("cosign-key", "keys", []any{"env://K", "keys/new.key"}, "public_keys", []any{"a.pub"})
	check(t, "cosign", Signing(spec.Signing{p}), "")
	p = prov("cosign-key", "public_keys", []any{"a.pub"})
	check(t, "no key", Signing(spec.Signing{p}), "keys is required")
	p = prov("cosign-key", "keys", []any{}, "public_keys", []any{"a.pub"})
	check(t, "an empty list", Signing(spec.Signing{p}), "keys is required")
	p = prov("cosign-key", "keys", []any{"k"})
	check(t, "no public keys", Signing(spec.Signing{p}), "public_keys is required")
	p = prov("cosign-key", "key", "env://K", "public_keys", []any{"a.pub"})
	check(t, "the scalar key", Signing(spec.Signing{p}), "key is now keys, a list (every key in it signs every artifact): keys: [env://K]")
	p = prov("cosign-key", "keys", "env://K", "public_keys", []any{"a.pub"})
	check(t, "keys not a list", Signing(spec.Signing{p}), "keys is a list: keys: [env://K]")
	p = prov("cosign-key", "keys", []any{"env://K", ""}, "public_keys", []any{"a.pub"})
	check(t, "an empty key", Signing(spec.Signing{p}), "keys[1] is empty")
	p = prov("cosign-key", "keys", []any{"env://K", "env://K"}, "public_keys", []any{"a.pub"})
	check(t, "a key twice", Signing(spec.Signing{p}), "keys lists env://K twice")
	p = prov("gpg")
	check(t, "unknown", Signing(spec.Signing{p}), "unknown provider")
	key := prov("cosign-key", "keys", []any{"env://K"}, "public_keys", []any{"a.pub"})
	check(t, "none", Signing(spec.Signing{prov("none")}), "")
	check(t, "none beside a key", Signing(spec.Signing{key, prov("none")}), "none is listed beside another provider")
	check(t, "a provider twice", Signing(spec.Signing{key, key}), `provider "cosign-key" is listed twice`)
	keyless := func(edit ...any) spec.Provider {
		p := prov("cosign-keyless", append([]any{"issuer", "https://token.actions.githubusercontent.com", "repository", "acme/hello",
			"repository_id", 101, "owner_id", 7, "workflow", "release.yml", "tag", "v{v}"}, edit...)...)
		return p
	}
	check(t, "a workflow", Signing(spec.Signing{keyless()}), "")
	check(t, "a workflow beside a key", Signing(spec.Signing{key, keyless()}), "")
	check(t, "a workflow twice", Signing(spec.Signing{keyless(), keyless()}), `provider "cosign-keyless" is listed twice`)
	check(t, "a workflow with a typo", Signing(spec.Signing{keyless("branch", "main")}), "branch")
	check(t, "a workflow of no repository", Signing(spec.Signing{keyless("repository_id", 0)}), "cosign-keyless: ")
	if id, err := SigningIdentity(spec.Signing{key, keyless()}); err != nil || id == nil || id.RepositoryID != 101 || id.OwnerID != 7 || id.Tag != "v{v}" {
		t.Errorf("the identity beside a key: %+v %v", id, err)
	}
	if id, err := SigningIdentity(spec.Signing{key}); err != nil || id != nil {
		t.Errorf("no workflow: %+v %v", id, err)
	}
	check(t, "the second is bad", Signing(spec.Signing{key, prov("gpg")}), "unknown provider")
	for _, l := range []spec.Signing{nil, {prov("none")}} {
		if c, err := SigningKeys(l); err != nil || len(c.Keys)+len(c.PublicKeys) != 0 {
			t.Errorf("%v: keys %+v, %v", l, c, err)
		}
	}
	if c, err := SigningKeys(spec.Signing{key}); err != nil || !slices.Equal(c.PublicKeys, []string{"a.pub"}) {
		t.Errorf("keys %+v, %v", c, err)
	}
	// A bad list is an error, never no key nor a part of the keys: yank, prune and verify run no lint.
	for want, l := range map[string]spec.Signing{
		"keys is required":               {prov("cosign-key")},
		"is listed twice":                {key, key},
		`unknown provider "cosign-keys"`: {prov("cosign-keys")},
		"none is listed beside another":  {prov("none"), key},
	} {
		c, err := SigningKeys(l)
		check(t, "keys of a bad list", err, want)
		if len(c.Keys)+len(c.PublicKeys) != 0 {
			t.Errorf("%s: keys %+v beside the error", want, c)
		}
	}
}

func TestHealth(t *testing.T) {
	ok := []any{"service", "api", "port", 8000, "path", "/ready"}
	svc, err := Health(prov("http-json", append(ok, "expect", map[string]any{"status": "ready"})...), images)
	check(t, "http-json", err, "")
	if svc != "api" {
		t.Errorf("service = %q", svc)
	}
	_, err = Health(prov("http-json", ok...), images)
	check(t, "http-json no expect", err, "expect is required")
	_, err = Health(prov("http-status", ok...), images)
	check(t, "http-status default 200", err, "")
	_, err = Health(prov("http-status", append(ok, "expect", 500)...), images)
	check(t, "http-status 500", err, "not a success status")
	// Both sides of the TCP port range.
	for _, port := range []int{0, 65536} {
		_, err = Health(prov("http-status", "service", "api", "port", port, "path", "/r"), images)
		check(t, "port", err, "not a TCP port")
	}
	for _, port := range []int{1, 65535} {
		_, err = Health(prov("http-status", "service", "api", "port", port, "path", "/r"), images)
		check(t, "port", err, "")
	}
	_, err = Health(prov("http-status", "port", 1, "path", "/r"), images)
	check(t, "no service", err, "service is required")
	_, err = Health(prov("http-status", append(ok, "liveness_path", "health")...), images)
	check(t, "liveness path", err, "liveness_path")
	_, err = Health(prov("command", "image", "api", "env", []any{}, "cmd", []any{"x"}), images)
	check(t, "command", err, "")
	_, err = Health(prov("command", "image", "web", "cmd", []any{"x"}), images)
	check(t, "command image", err, "not an images key")
	_, err = Health(prov("command", "image", "api", "env", []any{}), images)
	check(t, "command cmd", err, "cmd is required")
	_, err = Health(prov("command", "env", []any{}, "cmd", []any{"x"}), images)
	check(t, "command no image", err, "image is required")
	_, err = Health(prov("command", "image", "api", "env", []any{}, "cmd", []any{"x"}, "timeout_s", -1), images)
	check(t, "command timeout", err, "timeout_s")
	_, err = Health(prov("command", "image", "api", "env", []any{}, "cmd", []any{"x"}, "timeout_s", 3600), images)
	check(t, "command timeout at the bound", err, "")
	_, err = Health(prov("command", "image", "api", "env", []any{}, "cmd", []any{"x"}, "timeout_s", 3601), images)
	check(t, "command timeout past the bound", err, "timeout_s must be 1 to 3600")
	// The command's env is the provision hook's, on every concern that runs one.
	cmdEnv := func(env ...any) spec.Provider {
		if env == nil {
			return prov("command", "image", "api", "cmd", []any{"x"})
		}
		return prov("command", "image", "api", "cmd", []any{"x"}, "env", env[0])
	}
	for _, c := range []struct {
		name string
		p    spec.Provider
		want string
	}{
		{"env missing", cmdEnv(), "env is required: the keys of the inputs, secrets and safe defaults the command reads ([] for none)"},
		{"env listed", cmdEnv([]any{"ADMIN_EMAIL", "SESSION_SECRET"}), ""},
		{"env name", cmdEnv([]any{"admin"}), `env: "admin" is not a variable name`},
		{"env twice", cmdEnv([]any{"A", "A"}), "env: A is listed twice"},
	} {
		_, err := Health(c.p, images)
		check(t, "health "+c.name, err, c.want)
		check(t, "schema compat "+c.name, SchemaCompat(c.p, images), c.want)
		check(t, "backup "+c.name, Backup(&c.p, images), c.want)
	}
	_, err = Health(spec.Provider{}, images)
	check(t, "missing", err, "provider is required")
	_, err = Health(prov("tcp"), images)
	check(t, "unknown", err, "unknown provider")
}

func TestSchemaCompat(t *testing.T) {
	check(t, "sql", SchemaCompat(prov("sql", "current", "SELECT 1", "barrier_after", "SELECT $1"), images), "")
	check(t, "sql no current", SchemaCompat(prov("sql"), images), "current is required")
	check(t, "sql barrier", SchemaCompat(prov("sql", "current", "x", "barrier_after", "SELECT 1"), images), "$1")
	check(t, "sql reads newer", SchemaCompat(prov("sql", "current", "x", "reads_newer_label", "l", "reads_newer_image", "api"), images), "")
	check(t, "sql label alone", SchemaCompat(prov("sql", "current", "x", "reads_newer_label", "l"), images), "go together")
	check(t, "sql image alone", SchemaCompat(prov("sql", "current", "x", "reads_newer_image", "api"), images), "go together")
	check(t, "sql label image", SchemaCompat(prov("sql", "current", "x", "reads_newer_label", "l", "reads_newer_image", "web"), images), "not an images key")
	check(t, "sql baseline", SchemaCompat(prov("sql", "current", "x", "baseline", 1), images), "")
	check(t, "sql no baseline", SchemaCompat(prov("sql", "current", "x", "baseline", 0), images), "")
	check(t, "sql negative baseline", SchemaCompat(prov("sql", "current", "x", "baseline", -1), images), "baseline -1")
	for _, c := range []struct {
		p    spec.Provider
		want int
		err  bool
	}{
		{prov("sql", "current", "x", "baseline", 2), 2, false},
		{prov("sql", "current", "x", "baseline", 1), 1, false},
		{prov("sql", "current", "x"), 1, false},
		{prov("none"), 1, false},
		{prov("sql", "current", "x", "baseline", -1), 0, true},
		{prov("sql", "current", "x", "baseline", "two"), 0, true},
		{prov("sql", "current", "x", "baseline", 2.5), 0, true},
		// Read alone: a config the provider refuses for another reason keeps its baseline.
		{prov("sql", "barrier_after", "no param", "baseline", 3), 3, false},
	} {
		b, err := SchemaBaseline(c.p)
		if b != c.want || (err != nil) != c.err {
			t.Errorf("SchemaBaseline(%v) = %d, %v", c.p.Config, b, err)
		}
	}
	check(t, "command", SchemaCompat(prov("command", "image", "api", "cmd", []any{"x"}, "env", []any{}), images), "")
	check(t, "none", SchemaCompat(prov("none"), images), "")
	check(t, "none with config", SchemaCompat(prov("none", "x", 1), images), "x")
	check(t, "missing", SchemaCompat(spec.Provider{}, images), "provider is required")
	check(t, "unknown", SchemaCompat(prov("flyway"), images), "unknown provider")
}

func TestProvision(t *testing.T) {
	check(t, "off", Provision("notes", nil, images), "")
	p := prov("container", "image", "api", "cmd", []any{"x"}, "env", []any{"ADMIN_EMAIL"}, "outputs", "creds.txt")
	check(t, "container", Provision("notes", &p, images), "")
	p = prov("container", "image", "api", "cmd", []any{"x"}, "env", []any{})
	check(t, "env empty", Provision("notes", &p, images), "")
	p = prov("container", "image", "api", "cmd", []any{"x"})
	check(t, "env missing", Provision("notes", &p, images), "env is required")
	p = prov("container", "image", "api", "cmd", []any{"x"}, "env", []any{"admin"})
	check(t, "env name", Provision("notes", &p, images), "not a variable name")
	p = prov("container", "image", "api", "cmd", []any{"x"}, "env", []any{"A", "A"})
	check(t, "env twice", Provision("notes", &p, images), "listed twice")
	p = prov("container", "image", "api", "cmd", []any{"x"}, "env", []any{}, "returns", []any{"ADMIN_KEY", "ADMIN_LOGIN"})
	check(t, "returns", Provision("notes", &p, images), "")
	p = prov("container", "image", "api", "cmd", []any{"x"}, "env", []any{}, "returns", []any{"admin_key"})
	check(t, "returns name", Provision("notes", &p, images), `returns: "admin_key" is not a variable name`)
	p = prov("container", "image", "api", "cmd", []any{"x"}, "env", []any{}, "returns", []any{"K", "K"})
	check(t, "returns twice", Provision("notes", &p, images), "returns: K is listed twice")
	for _, k := range []string{"STOWAGE_URL_API", "COMPOSE_PROJECT_NAME"} {
		p = prov("container", "image", "api", "cmd", []any{"x"}, "env", []any{}, "returns", []any{k})
		check(t, "returns "+k, Provision("notes", &p, images), "returns: "+k+" is a value the install records")
	}
	p = prov("container", "image", "web", "cmd", []any{"x"}, "env", []any{})
	check(t, "image", Provision("notes", &p, images), "not an images key")
	p = prov("container", "image", "api", "cmd", []any{"x"}, "env", []any{}, "outputs", "a/b")
	check(t, "outputs", Provision("notes", &p, images), "file name")
	for _, name := range []string{".env", "compose.yaml", "provision.env", "stowage-front.yaml", "snapshots", "notes-stow", "a\nb"} {
		p = prov("container", "image", "api", "cmd", []any{"x"}, "env", []any{}, "outputs", name)
		check(t, "outputs "+name, Provision("notes", &p, images), "not one the install writes")
	}
	p = prov("container", "image", "api", "cmd", []any{"x"}, "env", []any{}, "outputs", "env.txt")
	check(t, "outputs env.txt", Provision("notes", &p, images), "")
	for name, want := range map[string]string{"": "", "default": "", "data-1.x_y": "", "a b": "is not a compose network's name", "../x": "is not a compose network's name", "a\nb": "is not a compose network's name"} {
		p = prov("container", "image", "api", "cmd", []any{"x"}, "env", []any{}, "network", name)
		check(t, "network "+name, Provision("notes", &p, images), want)
	}
	p = prov("container", "image", "api", "cmd", []any{"x"}, "env", []any{}, "network", []any{"a", "b"})
	check(t, "networks", Provision("notes", &p, images), "cannot unmarshal")
	p = prov("script")
	check(t, "unknown", Provision("notes", &p, images), "unknown provider")
}

func TestBackup(t *testing.T) {
	check(t, "off", Backup(nil, images), "")
	cases := []struct {
		name string
		p    spec.Provider
		want string
	}{
		{"one profile", prov("pg-age-rclone", "profiles", map[string]any{"full": "all"}), ""},
		{"no profiles", prov("pg-age-rclone"), "profiles is required"},
		{"bad string", prov("pg-age-rclone", "profiles", map[string]any{"full": "some"}), "\"all\", a table list, or { exclude"},
		{"empty list", prov("pg-age-rclone", "profiles", map[string]any{"full": []any{}}), "lists no table"},
		{"non-string table", prov("pg-age-rclone", "profiles", map[string]any{"full": []any{1}}), "non-string table"},
		{"bad type", prov("pg-age-rclone", "profiles", map[string]any{"full": 3}), "\"all\", a table list, or { exclude"},
		{"exclude", prov("pg-age-rclone", "profiles", map[string]any{"lean": map[string]any{"exclude": []any{"events", "audit.log_*", "t?"}}}), ""},
		{"exclude none", prov("pg-age-rclone", "profiles", map[string]any{"lean": map[string]any{"exclude": []any{}}}), "or { exclude: [pattern, …] }"},
		{"exclude and more", prov("pg-age-rclone", "profiles", map[string]any{"lean": map[string]any{"exclude": []any{"t"}, "tables": []any{"u"}}}), "or { exclude: [pattern, …] }"},
		{"exclude a quote", prov("pg-age-rclone", "profiles", map[string]any{"lean": map[string]any{"exclude": []any{`t"; DROP`}}}), "is not a table pattern"},
		{"exclude three parts", prov("pg-age-rclone", "profiles", map[string]any{"lean": map[string]any{"exclude": []any{"a.b.c"}}}), "is not a table pattern"},
		{"default needed", prov("pg-age-rclone", "profiles", map[string]any{"a": "all", "b": []any{"t"}}), "default_profile is required"},
		{"default unknown", prov("pg-age-rclone", "default_profile", "c", "profiles", map[string]any{"a": "all"}), "is not a profile"},
		{"profile with a dash", prov("pg-age-rclone", "profiles", map[string]any{"full-x": "all"}), "lowercase letters and digits"},
		{"profile in capitals", prov("pg-age-rclone", "profiles", map[string]any{"Full": "all"}), "lowercase letters and digits"},
		{"profile of 32", prov("pg-age-rclone", "profiles", map[string]any{strings.Repeat("a", 32): "all"}), ""},
		{"profile of 33", prov("pg-age-rclone", "profiles", map[string]any{strings.Repeat("a", 33): "all"}), "lowercase letters and digits"},
		{"volumes", prov("pg-age-rclone", "profiles", map[string]any{"full": "all"}, "volumes", []any{"uploads", "keys.d_1"}), ""},
		{"volume not a key", prov("pg-age-rclone", "profiles", map[string]any{"full": "all"}, "volumes", []any{"../uploads"}), `volumes[0] "../uploads" is not a compose volume's key`},
		{"volume twice", prov("pg-age-rclone", "profiles", map[string]any{"full": "all"}, "volumes", []any{"a", "b", "a"}), `volumes[2] "a" is listed twice`},
		{"volumes alone", prov("volumes-age-rclone", "volumes", []any{"state"}), ""},
		{"volumes alone, none", prov("volumes-age-rclone"), "volumes-age-rclone: volumes is required"},
		{"volumes alone, empty", prov("volumes-age-rclone", "volumes", []any{}), "volumes-age-rclone: volumes is required"},
		{"volumes alone, twice", prov("volumes-age-rclone", "volumes", []any{"a", "a"}), `volumes-age-rclone: volumes[1] "a" is listed twice`},
		{"volumes alone, not a key", prov("volumes-age-rclone", "volumes", []any{"../a"}), `volumes-age-rclone: volumes[0] "../a" is not a compose volume's key`},
		{"volumes alone, profiles", prov("volumes-age-rclone", "volumes", []any{"a"}, "profiles", map[string]any{"full": "all"}), "profiles"},
		{"command", prov("command", "image", "api", "cmd", []any{"x"}, "env", []any{}), ""},
		{"unknown", prov("restic"), "unknown provider"},
	}
	for _, c := range cases {
		check(t, c.name, Backup(&c.p, images), c.want)
	}
}

// A volumes-age-rclone backup dumps nothing and has one profile, which names its files.
func TestAVolumesBackupDumpsNothing(t *testing.T) {
	p := prov("volumes-age-rclone", "volumes", []any{"state", "keys"})
	got, err := DecodeBackup(&p)
	if err != nil || got.Dump || got.Default != VolumesProfile || len(got.Profiles) != 1 || got.Profiles[VolumesProfile] != nil || !slices.Equal(got.Volumes, []string{"state", "keys"}) {
		t.Fatalf("%+v %v", got, err)
	}
	p = prov("pg-age-rclone", "profiles", map[string]any{"full": "all"})
	if got, err := DecodeBackup(&p); err != nil || !got.Dump {
		t.Fatalf("%+v %v", got, err)
	}
}

// With several bad profiles, the same one is reported every time.
func TestBackupReportsDeterministically(t *testing.T) {
	p := prov("pg-age-rclone", "default_profile", "a", "profiles", map[string]any{"a": 1, "b": 2, "c": 3, "d": 4})
	first := Backup(&p, images).Error()
	for range 20 {
		if got := Backup(&p, images).Error(); got != first {
			t.Fatalf("%q then %q", first, got)
		}
	}
}

// DecodeCommand returns the decoded command beside its check's refusal, and the zero command when
// its decode fails: the linter reads the rest of a command whose check refuses.
func TestDecodeCommandKeepsTheCommandItsCheckRefuses(t *testing.T) {
	t.Parallel()
	c, err := DecodeCommand(spec.Provider{Name: "command", Config: map[string]any{"image": "nope", "cmd": []any{"x"}, "env": []any{"A"}}}, images)
	if err == nil || !slices.Equal(c.Keys(), []string{"A"}) {
		t.Errorf("a refused check: %+v %v", c, err)
	}
	c, err = DecodeCommand(spec.Provider{Name: "command", Config: map[string]any{"image": "api", "cmd": []any{"x"}, "env": []any{"A"}, "typo": 1}}, images)
	if err == nil || c.Keys() != nil || c.Image != "" {
		t.Errorf("a failed decode: %+v %v", c, err)
	}
}
