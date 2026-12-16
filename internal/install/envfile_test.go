package install

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEnvFileCheckRefusesTotal: the recorded values' sum is bounded at maxEnvTotal, on both sides.
func TestEnvFileCheckRefusesTotal(t *testing.T) {
	t.Parallel()
	fill := func(total int) *EnvFile {
		e := NewEnvFile()
		for i := 0; total > 0; i++ {
			k := "K" + strings.Repeat("A", i%5) + string(rune('A'+i/5%26)) + string(rune('A'+i/130))
			n := min(total-len(k)-2, 60<<10)
			e.Set(k, strings.Repeat("v", n))
			total -= len(k) + n + 2
		}
		return e
	}
	if err := fill(maxEnvTotal).Check(); err != nil {
		t.Fatalf("a file of exactly %d bytes refused: %v", maxEnvTotal, err)
	}
	err := fill(maxEnvTotal + 1).Check()
	if err == nil || !strings.Contains(err.Error(), "shorter values") {
		t.Fatalf("a file one byte over: %v", err)
	}
}

// testRecord is an empty install's record: what makes a .env one (readRecord).
func testRecord() *EnvFile {
	e := NewEnvFile()
	e.Set(recordKey, "notes")
	return e
}

// A .env is an install's record only when it holds STOWAGE_NAME: one without it, read or not
// read, is no install — a verb that needs one is refused absent, naming --dir, and install never
// replaces it; one that does not read but holds a STOWAGE_NAME line is a damaged record, refused
// with what does not read (never absent).
func TestAForeignEnvIsNoInstall(t *testing.T) {
	t.Parallel()
	for _, foreign := range []string{"not KEY=value\n", "DATABASE_URL='postgres://dev'\n", "", " STOWAGE_NAME=x y\n"} {
		e := newEnv(t)
		if err := os.MkdirAll(e.dir, 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(e.dir, envName)
		if err := os.WriteFile(path, []byte(foreign), 0o600); err != nil {
			t.Fatal(err)
		}
		err := e.installer(nil).StatusJSON(context.Background())
		if !isAbsent(err) || !strings.Contains(err.Error(), "not an install's record") {
			t.Errorf("%q: status: %v", foreign, err)
		}
		if r, _ := Refusal(err); !strings.Contains(r.Fix, "--dir") {
			t.Errorf("%q: status's fix: %q", foreign, r.Fix)
		}
		err = e.install(nil)
		if r, ok := Refusal(err); !ok || r.Absent || !strings.Contains(err.Error(), "would replace its .env") || !strings.Contains(r.Fix, "--dir") {
			t.Errorf("%q: install: %v", foreign, err)
		}
		if raw, _ := os.ReadFile(path); string(raw) != foreign || len(e.docker.ran("pull")) != 0 {
			t.Errorf("%q: the .env was replaced, or images pulled: %q", foreign, raw)
		}
		// Nothing of an install is read there: no recorded value, no recorded CA.
		if err := os.WriteFile(filepath.Join(e.dir, RegistryCAFile), []byte("stray"), 0o644); err != nil {
			t.Fatal(err)
		}
		in := e.installer(nil)
		if ca, err := in.registryCA(); ca != nil || err != nil {
			t.Errorf("%q: the CA beside it: %q %v", foreign, ca, err)
		}
		if get, err := in.installedEnv(); err != nil || get("DATABASE_URL") != "" {
			t.Errorf("%q: its values read as recorded: %v", foreign, err)
		}
	}
	for _, damaged := range []string{"STOWAGE_NAME='notes'\nnot KEY=value\n", "STOWAGE_NAME=notes\n"} {
		e := newEnv(t)
		if err := os.MkdirAll(e.dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(e.dir, envName), []byte(damaged), 0o600); err != nil {
			t.Fatal(err)
		}
		for verb, err := range map[string]error{"status": e.installer(nil).StatusJSON(context.Background()), "install": e.install(nil)} {
			if err == nil || isAbsent(err) || !strings.Contains(err.Error(), "not KEY='value'") {
				t.Errorf("%q: %s: %v", damaged, verb, err)
			}
		}
	}
}
