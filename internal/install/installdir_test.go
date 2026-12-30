package install

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/pflag"

	"github.com/norvexlabs/stowage/internal/testutil"
)

// writeRecord makes dir hold the install record of project name.
func writeRecord(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, envName), []byte(recordKey+"='"+name+"'\n"+projectVar+"='"+name+"-1'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A run without --dir acts on the install its <short>-stow lives in, from inside it or beside it;
// else on the install the current directory holds (a damaged record included: the verb then says
// why); else on ./<name>, another project's install being none of this one's. Run from inside
// another install of the project than its own, it refuses.
func TestDefaultDirIsTheInstallsOwn(t *testing.T) {
	t.Parallel()
	notes, second, other, damaged, elsewhere := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	writeRecord(t, notes, "notes")
	writeRecord(t, second, "notes")
	writeRecord(t, other, "atlas")
	if err := os.WriteFile(filepath.Join(damaged, envName), []byte(recordKey+"='notes'\nnot a line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	installed, generic := filepath.Join(notes, "notes-stow"), filepath.Join(elsewhere, "notes-stow")
	for _, c := range []struct{ name, self, cwd, want string }{
		{"installed, from inside", installed, notes, notes},
		{"installed, from beside", installed, elsewhere, notes},
		{"installed, from another project's install", installed, other, notes},
		{"installed, its record damaged", filepath.Join(damaged, "notes-stow"), elsewhere, damaged},
		{"generic, from inside", generic, notes, notes},
		{"generic, inside a damaged record", generic, damaged, damaged},
		{"generic, elsewhere", generic, elsewhere, "./notes"},
		{"generic, in another project's install", generic, other, "./notes"},
		{"in another project's install", filepath.Join(other, "notes-stow"), elsewhere, "./notes"},
	} {
		if got, err := defaultDir("notes", "notes-stow", c.self, c.cwd); err != nil || got != c.want {
			t.Errorf("%s: %q %v, want %q", c.name, got, err, c.want)
		}
	}
	_, err := defaultDir("notes", "notes-stow", installed, second)
	if r, ok := Refusal(err); !ok || r.Reason != second+" holds an install of notes, and this notes-stow is "+notes+"'s: without --dir the install meant is not known" ||
		r.Fix != "give the install with --dir: --dir . for this one, or run its own ./notes-stow" {
		t.Errorf("from inside another install: %v", err)
	}
}

// --dir given is the operator's choice, whatever it says (./<name> included); not given, it is not.
func TestDirFlagRecordsItWasGiven(t *testing.T) {
	t.Parallel()
	dir, given := "./notes", false
	fs := pflag.NewFlagSet("x", pflag.ContinueOnError)
	fs.Var(dirValue{&dir, &given}, "dir", "")
	if err := fs.Parse(nil); err != nil || given || dir != "./notes" {
		t.Fatalf("not given: %v %v %q", err, given, dir)
	}
	if err := fs.Parse([]string{"--dir", "./notes"}); err != nil || !given || dir != "./notes" {
		t.Errorf("given: %v %v %q", err, given, dir)
	}
}

// The generic installer run without --dir from inside an install acts on it: the CLI resolves the
// directory (defaultDir) on every verb taking --dir, and --dir given wins. A fake docker on PATH
// records what each run asks it.
func TestGenericInstallerInsideAnInstallActsOnIt(t *testing.T) {
	r, _ := testInstaller(t, "1.0.0")
	dir, bin := t.TempDir(), t.TempDir()
	writeRecord(t, dir, r.Spec.Name)
	calls := filepath.Join(bin, "calls")
	if err := testutil.WriteExecutable(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho \"$*\" >> "+calls+"\nexit 1\n")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Chdir(dir)
	run := func(args ...string) string {
		_ = os.Remove(calls)
		cmd := newCommand(r, filepath.Join(t.TempDir(), r.Ctl()), io.Discard, io.Discard, K8sOptions{}, nil)
		cmd.SetArgs(args)
		_ = cmd.Execute()
		raw, _ := os.ReadFile(calls)
		return string(raw)
	}
	if got := run("status"); !strings.Contains(got, "--project-directory "+dir+" ") {
		t.Errorf("status inside the install asked docker:\n%s", got)
	}
	other := t.TempDir()
	writeRecord(t, other, r.Spec.Name)
	if got := run("status", "--dir", other); !strings.Contains(got, "--project-directory "+other+" ") {
		t.Errorf("status --dir asked docker:\n%s", got)
	}
	// A verb without --dir runs there as anywhere.
	cmd := newCommand(r, filepath.Join(t.TempDir(), r.Ctl()), io.Discard, io.Discard, K8sOptions{}, nil)
	cmd.SetArgs([]string{"k8s", "tune"})
	if err := cmd.Execute(); err != nil {
		t.Errorf("k8s tune inside an install: %v", err)
	}
}
