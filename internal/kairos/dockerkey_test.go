package kairos

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/norvexlabs/stowage/internal/testutil"
)

// The recipe's check of Docker's apt key, run as rendered with a gpg that lists the keys a file
// would hold: Docker's alone passes, and apt is given the file after the check.
func TestTheBundleTakesDockersAptKeyAlone(t *testing.T) {
	t.Parallel()
	df, err := Dockerfile(params)
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(df), `&& k="$(gpg `)
	check, after, ok2 := strings.Cut(rest, "&& gpg --dearmor -o /etc/apt/keyrings/docker.gpg ")
	if !ok || !ok2 || !strings.Contains(after, "apt-get install -y --no-install-recommends docker-ce ") {
		t.Fatal("the recipe does not check Docker's key before apt is given it")
	}
	script := `k="$(gpg ` + strings.TrimSuffix(strings.TrimSpace(check), `\`) + "\necho taken\n"

	const docker, other = "9DC858229FC7DD38854AE2D88D81803C0EBFCD88", "0000000000000000000000000000000000000001"
	// As gpg --with-colons lists a key: its primary key's fingerprint, then its subkey's.
	key := func(fpr string) string {
		return "pub:-:4096:1:X:1:::-:::escaESCA:\nfpr:::::::::" + fpr + ":\nuid:-::::1::X::X:\nsub:-:4096:1:Y:1::::::s:\nfpr:::::::::D3306A018370199E527AE7997EA0A9C3F273FCD8:\n"
	}
	for name, tc := range map[string]struct {
		keys  string
		taken bool
	}{
		"Docker's":                {key(docker), true},
		"another":                 {key(other), false},
		"another after Docker's":  {key(docker) + key(other), false},
		"another before Docker's": {key(other) + key(docker), false},
		"Docker's as a subkey":    {strings.Replace(key(other), "D3306A018370199E527AE7997EA0A9C3F273FCD8", docker, 1), false},
		"none":                    {"", false},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "keys"), []byte(tc.keys), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := testutil.WriteExecutable(filepath.Join(dir, "gpg"), []byte("#!/bin/sh\ncat '"+dir+"/keys'\n")); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH")}
		out, err := cmd.CombinedOutput()
		if taken := err == nil && string(out) == "taken\n"; taken != tc.taken {
			t.Errorf("%s: taken %v, want %v (%v: %s)", name, taken, tc.taken, err, out)
		}
		if !tc.taken && !strings.Contains(string(out), "not Docker's published "+docker) {
			t.Errorf("%s: the refusal says %q", name, out)
		}
	}
}
