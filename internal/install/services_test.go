package install

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/norvexlabs/stowage/internal/spec"
)

// servicesEnv is an install whose stack's services are api, postgres and the front.
func servicesEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	if err := e.install(nil); err != nil {
		t.Fatal(err)
	}
	e.docker.answer = func(a string) ([]byte, bool, error) {
		if strings.HasSuffix(a, " config --services") {
			return []byte("api\npostgres\nstowage-front\n"), true, nil
		}
		return nil, false, nil
	}
	return e
}

// lastCall is the last command the fake engine ran, after the compose files.
func (e *env) lastCall() string {
	c := e.docker.calls[len(e.docker.calls)-1].Args
	for i := len(c) - 1; i >= 0; i-- {
		if c[i] == "-f" {
			return strings.Join(c[i+2:], " ")
		}
	}
	return strings.Join(c, " ")
}

func TestServiceVerbsOnDocker(t *testing.T) {
	t.Parallel()
	e := servicesEnv(t)
	in := e.installer(nil)
	ctx := context.Background()
	if err := in.Ps(ctx, false); err != nil || e.lastCall() != "ps --all" {
		t.Fatalf("ps: %v %q", err, e.lastCall())
	}
	if err := in.Ps(ctx, true); err != nil || e.lastCall() != "ps --all --format json" {
		t.Fatalf("ps --json: %v %q", err, e.lastCall())
	}
	for _, c := range []struct {
		tail   int
		follow bool
		want   string
	}{{1, false, "logs --no-color --tail 1 api"}, {maxLogTail, true, "logs --no-color --tail 5000 --follow api"}} {
		if err := in.Logs(ctx, "api", c.tail, c.follow); err != nil || e.lastCall() != c.want {
			t.Errorf("logs --tail %d: %v %q", c.tail, err, e.lastCall())
		}
	}
	for _, tail := range []int{0, maxLogTail + 1} {
		if err := in.Logs(ctx, "api", tail, false); err == nil || !strings.Contains(err.Error(), "1 to 5000") {
			t.Errorf("logs --tail %d: %v", tail, err)
		}
	}
	if err := in.Logs(ctx, "nope", 10, false); err == nil || err.Error() != `"nope" is no service of the stack (api, postgres, stowage-front)` {
		t.Errorf("an unknown service: %v", err)
	}
	for _, verb := range ServiceVerbs {
		if err := in.Service(ctx, verb, "stowage-front"); err != nil || e.lastCall() != verb+" stowage-front" {
			t.Errorf("%s: %v %q", verb, err, e.lastCall())
		}
	}
	if err := in.Service(ctx, "kill", "api"); err == nil || !strings.Contains(err.Error(), `unknown verb "kill"`) {
		t.Errorf("kill: %v", err)
	}
	// Never during an upgrade, a rollback, a provision or a reset-db.
	unlock, err := lockFile(filepath.Join(e.dir, lifecycleLock))
	if err != nil {
		t.Fatal(err)
	}
	n := len(e.docker.calls)
	if err := in.Service(ctx, "restart", "api"); err == nil || !strings.Contains(err.Error(), "already running for this install") || strings.Contains(e.lastCall(), "restart") {
		t.Errorf("restart under the lock: %v (%d calls before, %q)", err, n, e.lastCall())
	}
	unlock()
}

func TestExecOnDocker(t *testing.T) {
	t.Parallel()
	e := servicesEnv(t)
	in := e.installer(nil)
	ctx := context.Background()
	if err := in.Exec(ctx, "postgres", nil, nil, false); err == nil || !strings.Contains(err.Error(), "give the command after --") {
		t.Fatalf("no command: %v", err)
	}
	if err := in.Exec(ctx, "postgres", []string{"pg_isready", "-U", "notes"}, nil, false); err != nil || e.lastCall() != "exec -T postgres pg_isready -U notes" {
		t.Fatalf("exec: %v %q", err, e.lastCall())
	}
	if err := in.Exec(ctx, "postgres", []string{"sh"}, nil, true); err != nil || e.lastCall() != "exec postgres sh" {
		t.Fatalf("exec on a terminal: %v %q", err, e.lastCall())
	}
	answer := e.docker.answer
	e.docker.answer = func(a string) ([]byte, bool, error) {
		if strings.HasSuffix(a, " exec -T postgres false") {
			return nil, true, exitCode(3)
		}
		return answer(a)
	}
	var code ExitCode
	if err := in.Exec(ctx, "postgres", []string{"false"}, nil, false); !errors.As(err, &code) || code != 3 {
		t.Fatalf("the command's exit status: %v", err)
	}
}

func TestSchemaOnDocker(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.r, e.self = testInstallerWith(t, "1.0.0", func(s *spec.Spec) {
		s.Database.SchemaCompat = spec.Provider{Name: "sql", Config: map[string]any{
			"current":       "SELECT max(version) FROM migrations",
			"barrier_after": "SELECT count(*) > 0 FROM migrations WHERE version > $1 AND barrier"}}
	})
	var asked []string
	e.docker.psql = func(q string) (string, error) {
		asked = append(asked, q)
		if strings.HasPrefix(q, "SELECT max") {
			return "12", nil
		}
		if strings.Contains(q, "version > 10 ") {
			return "t", nil
		}
		return "f", nil
	}
	if err := e.install(nil); err != nil {
		t.Fatal(err)
	}
	in := e.installer(nil)
	ctx := context.Background()
	e.out.Reset()
	if err := in.Schema(ctx, "", false); err != nil || e.out.String() != "migration  12\n" {
		t.Fatalf("no release kept: %v %q", err, e.out)
	}
	e.out.Reset()
	if err := in.Schema(ctx, "11", false); err != nil || e.out.String() != "migration  12\nbarriers   after 11: none\n" {
		t.Fatalf("--after 11: %v %q", err, e.out)
	}
	for _, bad := range []string{"011", "x", "1234567890123456"} {
		if err := in.Schema(ctx, bad, false); err == nil || !strings.Contains(err.Error(), "a migration number") {
			t.Errorf("--after %s: %v", bad, err)
		}
	}
	if err := os.MkdirAll(filepath.Join(e.dir, PrevDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dir, PrevDir, prevState), []byte(`{"project_version": "0.9.0", "revision": 2, "schema": "10"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	e.out.Reset()
	if err := in.Schema(ctx, "", false); err != nil || e.out.String() !=
		"migration  12\nkept       0.9.0 (revision 2), at migration 10 before the upgrade: `rollback` goes back to it\nbarriers   after 10: a rollback barrier after migration 10\n" {
		t.Fatalf("a release kept: %v %q", err, e.out)
	}
	e.out.Reset()
	if err := in.Schema(ctx, "", true); err != nil || e.out.String() !=
		"{\n  \"migration\": \"12\",\n  \"kept\": {\n    \"project_version\": \"0.9.0\",\n    \"revision\": 2,\n    \"schema\": \"10\"\n  },\n  \"after\": \"10\",\n  \"barriers\": \"a rollback barrier after migration 10\"\n}\n" {
		t.Fatalf("--json: %v %q", err, e.out)
	}
	none := newEnv(t)
	if err := none.install(nil); err != nil {
		t.Fatal(err)
	}
	none.r.Spec.Database.SchemaCompat = spec.Provider{Name: "none"}
	if err := none.installer(nil).Schema(ctx, "", false); err == nil || !strings.Contains(err.Error(), "checks no schema") {
		t.Errorf("without schema_compat: %v", err)
	}
}

func TestUninstallOnDocker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	down := func(e *env) string {
		for _, c := range e.docker.calls {
			if a := strings.Join(c.Args, " "); strings.Contains(a, " down ") {
				return a[strings.Index(a, " down ")+1:]
			}
		}
		return ""
	}
	e := servicesEnv(t)
	if err := e.installer(nil).Uninstall(ctx, false); err == nil || !strings.Contains(err.Error(), "give --yes") || down(e) != "" {
		t.Fatalf("no terminal, no --yes: %v", err)
	}
	if err := e.installer(func(o *Options) { o.Prompt = &fakePrompter{answers: map[string]string{"confirm": "no"}} }).Uninstall(ctx, false); !errors.Is(err, ErrAborted) || down(e) != "" {
		t.Fatalf("answered no: %v", err)
	}
	// The backups kept on the host are in the directory: what deletes it says so.
	if err := os.MkdirAll(LocalBackupsDir(e.dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(LocalBackupsDir(e.dir), oldBackup+".pgdump.age"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	const kept = ", with the backups kept on the host (1)"
	if err := e.installer(func(o *Options) { o.Yes, o.DryRun = true, true }).Uninstall(ctx, true); err != nil || down(e) != "" || !strings.Contains(e.log.String(), e.dir+kept) {
		t.Fatalf("--dry-run: %v", err)
	}
	// The install's timers on the host, as `backup config` and the disk-pressure watch write them.
	units, host := t.TempDir(), &fakeHost{}
	for _, kind := range []string{"backup", "disk"} {
		for _, ext := range []string{".service", ".timer"} {
			if err := os.WriteFile(filepath.Join(units, installUnit("notes", kind, e.dir)+ext), []byte("[Unit]\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := e.installer(func(o *Options) { o.Yes, o.Systemd, o.Host = true, units, host }).Uninstall(ctx, false); err != nil || down(e) != "down --remove-orphans" {
		t.Fatalf("--yes: %v %q", err, down(e))
	}
	if left, _ := os.ReadDir(units); len(left) != 0 || !strings.Contains(fmt.Sprint(host.calls()), "systemctl disable --now "+installUnit("notes", "disk", e.dir)+".timer") {
		t.Fatalf("the timers: %v left, ran %v", left, host.calls())
	}
	if _, err := os.Stat(filepath.Join(e.dir, ".env")); err != nil || !strings.Contains(e.out.String(), "kept: its volumes and "+e.dir) {
		t.Fatalf("the data kept: %v\n%s", err, e.out)
	}
	e.docker.calls = nil
	p := &fakePrompter{answers: map[string]string{"confirm": "delete"}}
	if err := e.installer(func(o *Options) { o.Prompt = p }).Uninstall(ctx, false); err != nil || down(e) != "down --remove-orphans" || len(e.docker.ran("volume ls")) != 1 {
		t.Fatalf("answered delete: %v %q", err, down(e))
	}
	if _, err := os.Stat(e.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the install directory is left: %v", err)
	}
	if len(p.forms) != 1 || len(p.forms[0].Questions[0].Choices) != 3 || p.forms[0].Questions[0].Choices[2].Label != "Yes, and delete the data"+kept || !strings.Contains(e.log.String(), "deleting "+e.dir+kept) {
		t.Errorf("the question: %+v", p.forms)
	}
	if err := e.installer(func(o *Options) { o.Yes = true }).Uninstall(ctx, false); err == nil || !strings.Contains(err.Error(), "holds no install") {
		t.Errorf("uninstalled already: %v", err)
	}
}

// An uninstall removes what the operator's consent applied (tune --apply), and refuses without root.
func TestUninstallOnDockerRevertsTheGateway(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := servicesEnv(t)
	e.r.Nftables = map[string][]byte{"vpn": []byte("table inet vpn {\n}\n")}
	if err := os.WriteFile(filepath.Join(e.dir, GatewayFile), []byte(`{"digest":"00000000","dir":"`+e.dir+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	units, host := t.TempDir(), &gwHost{tables: map[string]bool{}, jumps: map[string]int{}, chain: map[string]bool{}}
	opts := func(euid int) func(o *Options) {
		return func(o *Options) {
			o.Yes, o.Systemd, o.Host, o.GatewayRun, o.Euid = true, units, host, t.TempDir(), func() int { return euid }
		}
	}
	if err := e.installer(opts(1000)).Uninstall(ctx, false); err == nil || !strings.Contains(err.Error(), "removing them takes root") {
		t.Fatalf("not root: %v", err)
	}
	if err := e.installer(opts(0)).Uninstall(ctx, false); err != nil {
		t.Fatal(err)
	}
	if fileExists(filepath.Join(e.dir, GatewayFile)) {
		t.Error("the consent outlived the uninstall")
	}
}

// An uninstall refuses a gateway record that does not read before anything goes, and leaves one
// of another directory as it is.
func TestUninstallOnDockerReadsTheGatewaysRecordFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := servicesEnv(t)
	if err := os.WriteFile(filepath.Join(e.dir, GatewayFile), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := e.installer(func(o *Options) { o.Yes = true }).Uninstall(ctx, false); err == nil || !strings.Contains(err.Error(), "fix or remove it, then uninstall again") || slices.ContainsFunc(e.docker.calls, func(c Cmd) bool { return slices.Contains(c.Args, "down") }) {
		t.Fatalf("a record that does not read: %v", err)
	}
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, GatewayFile), []byte(`{"digest":"00000000","dir":"`+other+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dir, GatewayFile), []byte(`{"digest":"00000000","dir":"`+other+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	host := &gwHost{tables: map[string]bool{}, jumps: map[string]int{}, chain: map[string]bool{}}
	if err := e.installer(func(o *Options) {
		o.Yes, o.Log, o.Host, o.Systemd, o.Euid = true, &log, host, t.TempDir(), func() int { return 1000 }
	}).Uninstall(ctx, false); err != nil || !strings.Contains(log.String(), "(the directory moved or copied)") || host.did("iptables") {
		t.Errorf("another directory's: %v %q", err, log.String())
	}
}

// schemaRunName is the container name of e's last schema command.
func schemaRunName(e *env) string {
	name := ""
	for _, c := range e.docker.ran("compose") {
		if i := slices.Index(c.Args, "--name"); i > 0 && c.Args[len(c.Args)-1] == SchemaService {
			name = c.Args[i+1]
		}
	}
	return name
}

// `schema` takes no lock and shares no name or file with a rollback's check: each runs under the
// other, both checked, neither's container removed or refused; two verbs at once too.
func TestTheSchemaVerbRunsBesideARollback(t *testing.T) {
	t.Parallel()
	e := upgraded(t)
	e.schemaAt("7", nil, true)
	var out [3]bytes.Buffer
	verb := func(i int) error {
		in := e.installer(nil)
		in.O.Out = &out[i]
		return in.Schema(context.Background(), "3", false)
	}
	// Every container of a run under way is there, just created, for whoever inspects it by name.
	live, names := map[string]bool{}, map[string]bool{}
	e.docker.answer = func(a string) ([]byte, bool, error) {
		f := strings.Fields(a)
		if name := f[len(f)-1]; live[name] {
			if f[0] == "rm" {
				t.Errorf("removed the container of a run under way: %s", a)
			}
			return []byte("created\n"), strings.HasPrefix(a, "container inspect"), nil
		}
		return nil, false, nil
	}
	answer, ran := e.docker.schema, 0
	e.docker.schema = func(s string, req map[string]any) (string, error) {
		name := schemaRunName(e)
		if live[name] {
			t.Errorf("two runs named %s", name)
		}
		live[name], names[name] = true, true
		defer delete(live, name)
		switch ran++; ran {
		case 1: // the first verb's
			if err := e.rollback(func(o *Options) { o.Exec = func(context.Context, string, []string) error { return nil } }); err != nil {
				t.Errorf("a rollback beside the verb: %v", err)
			}
		case 2: // the rollback's
			if err := verb(1); err != nil {
				t.Errorf("the verb beside a rollback: %v", err)
			}
		case 3: // the second verb's, the first's still there
			if err := verb(2); err != nil {
				t.Errorf("two verbs at once: %v", err)
			}
		}
		return answer(s, req)
	}
	if err := verb(0); err != nil {
		t.Fatal(err)
	}
	for i := range out {
		if got := out[i].String(); !strings.HasPrefix(got, "migration  7\n") || !strings.HasSuffix(got, "barriers   after 3: none\n") {
			t.Errorf("the verb %d: %q", i, got)
		}
	}
	if v := get(e.readEnv(), "STOWAGE_PROJECT_VERSION"); v != "1.0.0" || strings.Contains(e.log.String(), "going back unchecked") || !strings.Contains(e.log.String(), "the database is at 7; 1.0.0 reads past") {
		t.Errorf("went back to %s\n%s", v, e.log)
	}
	if left, _ := filepath.Glob(filepath.Join(e.dir, "*stowage-schema*")); len(left) != 0 || len(names) < 6 {
		t.Errorf("left %v, containers %v", left, names)
	}
}

// What a killed reader leaves goes with the next verb, or the next lifecycle run or uninstall, once
// its run is over whatever it did: its container past its time, its file past any run's. One
// under way stays.
func TestAKilledReaderIsRemoved(t *testing.T) {
	t.Parallel()
	for name, next := range map[string]func(e *env) error{
		"schema":    func(e *env) error { return e.installer(nil).Schema(context.Background(), "", false) },
		"provision": func(e *env) error { return e.installer(nil).Provision(context.Background()) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := upgraded(t)
			e.schemaAt("7", nil, true)
			now := time.Now()
			for f, age := range map[string]time.Duration{
				schemaRunPrefix + "0badf00d.yaml": readerFileAge + time.Minute, healthFilePrefix + "0badf00d_b.yaml": readerFileAge + time.Minute,
				schemaRunPrefix + "11223344.yaml": readerFileAge - time.Minute, healthFilePrefix + "11223344_b.yaml": readerFileAge - time.Minute,
			} {
				f = filepath.Join(e.dir, f)
				if err := os.WriteFile(f, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(f, now.Add(-age), now.Add(-age)); err != nil {
					t.Fatal(err)
				}
			}
			project := get(e.readEnv(), "COMPOSE_PROJECT_NAME")
			e.docker.answer = func(a string) ([]byte, bool, error) {
				if strings.HasPrefix(a, "ps --all --filter label=com.docker.compose.project="+project+" --filter label="+ReaderLabel+" ") {
					return fmt.Appendf(nil, "over %d\nlive %d\nodd x\n", now.Unix()-2, now.Unix()+60), true, nil
				}
				return nil, false, nil
			}
			if err := next(e); err != nil {
				t.Fatal(err)
			}
			var removed []string
			for _, c := range e.docker.ran("rm --force") {
				removed = append(removed, c.Args[len(c.Args)-1])
			}
			left, _ := filepath.Glob(filepath.Join(e.dir, ".stowage-*.yaml"))
			for i := range left {
				left[i] = filepath.Base(left[i])
			}
			if !slices.Equal(removed, []string{"over"}) || !slices.Equal(left, []string{healthFilePrefix + "11223344_b.yaml", schemaRunPrefix + "11223344.yaml"}) {
				t.Errorf("removed %v, files left %v", removed, left)
			}
		})
	}
}

// A run's reader is labelled with the time its run is over by, past its own bound; a lifecycle
// run's schema check is no reader, so nothing takes it for one.
func TestOnlyALocklessRunIsAReader(t *testing.T) {
	t.Parallel()
	e := upgraded(t)
	e.schemaAt("7", nil, true)
	until := func() []string {
		files := e.docker.schemaFiles
		return regexp.MustCompile(regexp.QuoteMeta(ReaderLabel) + `: "?([0-9]+)`).FindStringSubmatch(files[len(files)-1])
	}
	before := time.Now()
	if err := e.installer(nil).Schema(context.Background(), "", false); err != nil {
		t.Fatal(err)
	}
	m := until()
	if m == nil {
		t.Fatalf("no label:\n%s", e.docker.schemaFiles)
	}
	if n, _ := strconv.ParseInt(m[1], 10, 64); n < before.Add(30*time.Second+removeWait).Unix() || n > before.Add(readerFileAge).Unix() {
		t.Errorf("over by %d, now %d", n, before.Unix())
	}
	if err := e.rollback(func(o *Options) { o.Exec = func(context.Context, string, []string) error { return nil } }); err != nil {
		t.Fatal(err)
	}
	if m := until(); m != nil {
		t.Errorf("the rollback's own check is labelled a reader: %v", m)
	}
}

// A reader whose container a lifecycle run removed under it says why it ended.
func TestAReaderKilledSaysWhy(t *testing.T) {
	t.Parallel()
	e := upgraded(t)
	e.docker.schema = func(string, map[string]any) (string, error) { return "", exitCode(137) }
	if err := e.installer(nil).Schema(context.Background(), "", false); err == nil || !strings.Contains(err.Error(), "its container was killed (exit 137)") || !strings.Contains(err.Error(), "by a run that takes the stack down") {
		t.Errorf("%v", err)
	}
}

// heldNetwork is an engine whose `compose down` leaves the stack's network while a container is on
// it, exiting 0 as Compose does: readers those labelled, others the ones that are not; late
// starts that many more readers, one as each down begins.
type heldNetwork struct {
	readers, others []string
	late            int
	stale           bool // a network of an earlier release stays, with the containers oldOthers
	oldOthers       []string
	net             bool
	downs           []string
}

func (n *heldNetwork) answer(a string) ([]byte, bool, error) {
	switch {
	case strings.HasPrefix(a, "ps --all --filter label=com.docker.compose.project=") && strings.Contains(a, " --filter label="+ReaderLabel+" "):
		var b strings.Builder
		for _, r := range n.readers {
			fmt.Fprintf(&b, "%s %d\n", r, time.Now().Unix()+60)
		}
		return []byte(b.String()), true, nil
	case strings.HasPrefix(a, "rm --force "):
		id := strings.TrimPrefix(a, "rm --force ")
		n.readers = slices.DeleteFunc(n.readers, func(r string) bool { return r == id })
		return nil, true, nil
	case strings.Contains(a, " down --remove-orphans"):
		n.downs = append(n.downs, a[strings.Index(a, " down ")+1:])
		if n.late > 0 {
			n.late--
			n.readers = append(n.readers, fmt.Sprintf("late%d", n.late))
		}
		n.net = len(n.readers)+len(n.others) > 0
		return nil, true, nil
	case strings.HasPrefix(a, "network ls --quiet --filter label=com.docker.compose.project="):
		out := ""
		if n.net {
			out += "n1\n"
		}
		if n.stale {
			out += "n2\n"
		}
		return []byte(out), true, nil
	case strings.HasPrefix(a, "network inspect ") && strings.Contains(a, ".Containers"):
		out := ""
		if strings.HasSuffix(a, " n1") || strings.Contains(a, " n1 ") {
			out += strings.Join(append(append([]string{"p_default"}, n.readers...), n.others...), " ") + "\n"
		}
		if strings.HasSuffix(a, " n2") {
			out += strings.Join(append([]string{"p_old"}, n.oldOthers...), " ") + "\n"
		}
		return []byte(out), true, nil
	}
	return nil, false, nil
}

// down takes the networks with the stack: the readers on them are removed, one that starts
// meanwhile too, and another container that keeps one is named: an error where the network must
// go, else a warning, the run going on.
func TestDownTakesTheNetworks(t *testing.T) {
	t.Parallel()
	must := []string{"p_default"}
	for name, c := range map[string]struct {
		n         heldNetwork
		must      []string
		downs     int
		err, warn string
	}{
		"free":               {heldNetwork{}, must, 1, "", ""},
		"readers":            {heldNetwork{readers: []string{"a", "b"}}, must, 1, "", ""},
		"a late one":         {heldNetwork{late: 1}, must, 2, "", ""},
		"two late":           {heldNetwork{late: 2}, must, 3, "", ""},
		"never free":         {heldNetwork{late: 9}, must, 3, "p_default is held by late6", ""},
		"another's":          {heldNetwork{others: []string{"proxy", "shell"}}, must, 3, "p_default is held by proxy, shell", ""},
		"an old network":     {heldNetwork{stale: true}, must, 1, "", ""},
		"an old one held":    {heldNetwork{stale: true, oldOthers: []string{"proxy"}}, must, 1, "", "warning: p_old is held by proxy: the network stays as it is\n"},
		"both held":          {heldNetwork{stale: true, others: []string{"proxy"}, oldOthers: []string{"proxy"}}, must, 3, "removed: p_default is held by proxy: disconnect", ""},
		"unheld, must go":    {heldNetwork{stale: true}, []string{"p_old"}, 3, "", ""},
		"none must, held":    {heldNetwork{readers: []string{"a"}, others: []string{"proxy"}}, nil, 1, "", "warning: p_default is held by proxy: the network stays as it is\n"},
		"none must, readers": {heldNetwork{readers: []string{"a"}}, nil, 1, "", ""},
	} {
		var log bytes.Buffer
		in := &Installer{R: testRelease(t, "1.0.0"), O: Options{Dir: t.TempDir(), Log: &log, Docker: &fakeDocker{answer: c.n.answer}}}
		err := in.down(context.Background(), []string{"COMPOSE_PROJECT_NAME=p"}, c.must, "--timeout", "30")
		if len(c.n.downs) != c.downs || c.n.downs[0] != "down --remove-orphans --timeout 30" || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) || log.String() != c.warn {
			t.Errorf("%s: %v, ran %q, logged %q", name, err, c.n.downs, &log)
		}
	}
	for _, fails := range []string{"ps --all", "rm --force", "network ls", "network inspect"} {
		for _, must := range [][]string{{"p_default"}, nil} {
			n := heldNetwork{readers: []string{"a"}, stale: true}
			var log bytes.Buffer
			in := &Installer{R: testRelease(t, "1.0.0"), O: Options{Dir: t.TempDir(), Log: &log, Docker: &fakeDocker{answer: func(a string) ([]byte, bool, error) {
				if strings.HasPrefix(a, fails) {
					return nil, true, errors.New("engine gone")
				}
				return n.answer(a)
			}}}}
			err := in.down(context.Background(), []string{"COMPOSE_PROJECT_NAME=p"}, must)
			if must == nil && strings.HasPrefix(fails, "network") {
				if err != nil || !strings.Contains(log.String(), "warning: the stack is stopped, but") {
					t.Errorf("%s fails, none must go: %v, logged %q", fails, err, &log)
				}
			} else if err == nil || !strings.Contains(err.Error(), "engine gone") {
				t.Errorf("%s fails: %v", fails, err)
			}
		}
	}
}

// Every run that takes the stack down removes the readers on its networks. Another container that
// keeps one fails uninstall before it removes anything else, and a start before it goes on with
// the old network, naming it; reset-db warns of it and resets.
func TestEveryDownRemovesTheReaders(t *testing.T) {
	t.Parallel()
	on := true
	for name, run := range map[string]func(e *env) error{
		"uninstall": func(e *env) error {
			return e.installer(func(o *Options) { o.Yes = true }).Uninstall(context.Background(), true)
		},
		"reset-db": func(e *env) error {
			return e.installer(func(o *Options) { o.Yes = true }).Reset(context.Background())
		},
		"--ipv6": func(e *env) error { return e.install(func(o *Options) { o.IPv6 = &on }) },
	} {
		for _, other := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, another's %v", name, other), func(t *testing.T) {
				t.Parallel()
				e := installed(t)
				e.docker.model = `{"name": "notes", "networks": {"default": {"name": "p_default"}}}`
				n := &heldNetwork{readers: []string{"verb", "probe"}}
				if other {
					n.others = []string{"proxy"}
				}
				e.docker.answer = func(a string) ([]byte, bool, error) {
					if strings.HasPrefix(a, "network ls --filter ") && strings.Contains(a, IPv6Label) {
						return []byte("n1|p_default|default|\n"), true, nil
					}
					if strings.HasPrefix(a, "volume ls --filter ") {
						return []byte("v_postgres postgres\nv_uploads uploads\n"), true, nil
					}
					return n.answer(a)
				}
				e.docker.calls = nil
				err := run(e)
				if len(n.downs) == 0 || len(n.readers) != 0 {
					t.Fatalf("%v: downs %q, readers left %v", err, n.downs, n.readers)
				}
				if !other {
					if err != nil || n.net {
						t.Fatalf("%v, the network left: %v", err, n.net)
					}
					return
				}
				if name == "reset-db" {
					if err != nil || !strings.Contains(e.log.String(), "warning: p_default is held by proxy: the network stays as it is") || len(e.docker.ran("volume rm")) == 0 || !e.docker.composed(" up --detach ") {
						t.Fatalf("%v\n%s", err, e.log)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), "is held by proxy") {
					t.Fatalf("%v", err)
				}
				if !fileExists(filepath.Join(e.dir, envName)) || e.docker.deletedVolumes() || e.docker.composed(" up --detach ") {
					t.Errorf("went on past the held network: %v", err)
				}
			})
		}
	}
}

// composed reports whether a compose call holding s ran.
func (f *fakeDocker) composed(s string) bool {
	return slices.ContainsFunc(f.ran("compose"), func(c Cmd) bool { return strings.Contains(strings.Join(c.Args, " "), s) })
}

// A full disk, on which the anonymous volumes' record cannot be written, does not keep uninstall
// --data from freeing it: a warning, and they are deleted all the same.
func TestUninstallDataFreesAFullDisk(t *testing.T) {
	t.Parallel()
	anon := strings.Repeat("ab", 32)
	e := installed(t)
	e.docker.model = `{"name": "notes", "networks": {"default": {"name": "p_default"}}}`
	// A directory where the file goes: writing it fails, whoever runs the test.
	if err := os.MkdirAll(filepath.Join(e.dir, anonymousFile, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	e.docker.answer = func(a string) ([]byte, bool, error) {
		switch {
		case strings.HasPrefix(a, "ps --all --quiet --no-trunc "):
			return []byte("c1\n"), true, nil
		case strings.HasPrefix(a, "inspect --type container --format {{range .Mounts}}"):
			return []byte(anon + " \n"), true, nil
		}
		return nil, false, nil
	}
	e.docker.calls = nil
	err := e.installer(func(o *Options) { o.Yes = true }).Uninstall(context.Background(), true)
	if err != nil || !strings.Contains(e.log.String(), "warning: ") || !strings.Contains(e.log.String(), anonymousFile) || len(e.docker.ran("volume rm "+anon)) != 1 || fileExists(e.dir) {
		t.Fatalf("%v, removed %v, the directory there: %v\n%s", err, e.docker.ran("volume rm"), fileExists(e.dir), e.log)
	}
}

// readNetwork is an engine with a reader on the stack's network, and whose compose call holding on
// fails that network's removal the first busy times: said on its stream, as Compose does, else in
// its error. did is what became of the readers and of those calls, in order.
type readNetwork struct {
	Tool
	on, says string
	busy     int
	did      []string
	stdin    []string
}

func (n *readNetwork) Run(ctx context.Context, c Cmd) ([]byte, error) {
	a := strings.Join(c.Args, " ")
	switch {
	case strings.HasPrefix(a, "ps --all --filter label=com.docker.compose.project=") && strings.Contains(a, " --filter label="+ReaderLabel+" "):
		return fmt.Appendf(nil, "verb %d\n", time.Now().Unix()+60), nil
	case a == "rm --force verb":
		n.did = append(n.did, "removed")
		return nil, nil
	case strings.HasPrefix(a, "compose ") && strings.Contains(a, n.on):
		n.did = append(n.did, "ran")
		if c.Stdin != nil {
			b, _ := io.ReadAll(c.Stdin)
			n.stdin = append(n.stdin, string(b))
			c.Stdin = bytes.NewReader(b)
		}
		if n.busy > 0 {
			n.busy--
			if c.Stream != nil {
				_, _ = io.WriteString(c.Stream, n.says+"\n")
				return nil, exitCode(1)
			}
			return nil, fmt.Errorf("docker compose: exit status 1: %s", n.says)
		}
	}
	return n.Tool.Run(ctx, c)
}

const endpointsLeft = `error while removing network: network p_default has active endpoints (name:"verb" id:"1")`

// A start removes the readers before its first `up` when a network changed, or no record says it
// did not, and none when it did not; a reader that came meanwhile has them removed and `up` run
// once more, for that failure alone.
func TestAStartRemovesTheReadersOfAChangedNetwork(t *testing.T) {
	t.Parallel()
	const model = `{"name": "notes", "services": {"web": {"image": "reg/web:1"}}, "networks": {"default": {%s}}}`
	for name, c := range map[string]struct {
		changed, record string // record: what becomes of the last start's
		busy            int
		says            string
		did             []string
		fails           bool
	}{
		"unchanged":         {"", "", 0, "", []string{"ran"}, false},
		"changed":           {`"internal": true`, "", 0, "", []string{"removed", "ran"}, false},
		"no record":         {"", "gone", 0, "", []string{"removed", "ran"}, false},
		"unreadable":        {"", "not json", 0, "", []string{"removed", "ran"}, false},
		"a late one":        {`"internal": true`, "", 1, endpointsLeft, []string{"removed", "ran", "removed", "ran"}, false},
		"unforeseen":        {"", "", 1, endpointsLeft, []string{"ran", "removed", "ran"}, false},
		"another's stays":   {"", "", 9, endpointsLeft, []string{"ran", "removed", "ran"}, true},
		"another's failure": {"", "", 9, "port is already allocated", []string{"ran"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.docker.model = fmt.Sprintf(model, "")
			if err := e.install(nil); err != nil {
				t.Fatal(err)
			}
			record := filepath.Join(e.dir, NetworksFile)
			switch c.record {
			case "":
			case "gone":
				if err := os.Remove(record); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.WriteFile(record, []byte(c.record), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			e.docker.model = fmt.Sprintf(model, c.changed)
			n := &readNetwork{Tool: e.docker, on: " up --detach ", says: c.says, busy: c.busy}
			err := e.install(func(o *Options) { o.Docker = n })
			if (err != nil) != c.fails || !slices.Equal(n.did, c.did) {
				t.Errorf("%v: %q\n%s", err, n.did, e.log)
			}
		})
	}
}

// Every other command that can meet a changed network runs once more after a reader is removed:
// the containers made for their volumes, the front's CA written (its input whole again), an
// overlap's, the database's of a boot's rollback and of a restore.
func TestEveryUpSurvivesAReader(t *testing.T) {
	t.Parallel()
	again := []string{"ran", "removed", "ran"}
	for name, c := range map[string]struct {
		on  string
		run func(t *testing.T, n *readNetwork) error
	}{
		"made": {" up --no-start ", func(t *testing.T, n *readNetwork) error {
			e := newEnv(t)
			n.Tool = e.docker
			return e.install(func(o *Options) { o.Docker = n })
		}},
		"front CA": {" run --rm --no-deps -T --entrypoint sh " + FrontService, func(t *testing.T, n *readNetwork) error {
			e := frontCAEnv(t, nil)
			n.Tool = e.docker
			err := e.install(func(o *Options) { o.Docker, o.TLS = n, "internal" })
			if len(n.stdin) != 2 || n.stdin[0] == "" || n.stdin[0] != n.stdin[1] {
				t.Errorf("given %q", n.stdin)
			}
			return err
		}},
		"overlap": {" --scale web=2 web", func(t *testing.T, n *readNetwork) error {
			e := newEnv(t)
			e.r.Spec.Services = map[string]spec.Service{"web": {Update: spec.UpdateStartFirst}}
			e.docker.model = `{"name": "notes", "services": {"web": {"image": "reg/web:1"}}, "networks": {"default": {"name": "p_default"}}}`
			if err := e.install(nil); err != nil {
				return err
			}
			st := &engineState{containers: map[string][]string{"web": {"old1|/p-old1|running|0||h1|sha256:img|"}}, hash: map[string]string{"web": "h2"}}
			e.docker.answer = st.docker(e.docker.model).answer
			n.Tool = e.docker
			return e.install(func(o *Options) { o.Docker = n })
		}},
		"boot rollback": {" up --detach --wait postgres", func(t *testing.T, n *readNetwork) error {
			e, _ := vmUpgraded(t)
			n.Tool = e.docker
			return e.installer(func(o *Options) { vm(o); o.Docker = n }).BootRollback(context.Background())
		}},
		"restore": {" up --detach --wait --no-deps postgres", func(t *testing.T, n *readNetwork) error {
			e, d, _, key, obj := restoreVM(t)
			h := d.Handler()
			if err := os.WriteFile(filepath.Join(e.dir, volumesSplitFile), []byte(obj+"\n"), 0o600); err != nil {
				return err
			}
			n.Tool = e.docker
			d.O.Docker = n
			call(t, h, "POST", "/v1/restore", RestoreRequest{Object: obj, Identity: key.String(), Confirm: &Version{"1.0.0", 1}}, nil)
			if j := waitJob(t, h); j.State != "done" {
				return fmt.Errorf("%+v", j)
			}
			return nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := &readNetwork{on: c.on, says: endpointsLeft, busy: 1}
			err := c.run(t, n)
			// A start before it may have removed them for want of a record.
			did := n.did
			if i := slices.Index(did, "ran"); i > 0 {
				did = did[i:]
			}
			if err != nil || !slices.Equal(did[:min(len(did), 3)], again) {
				t.Errorf("%v: %q", err, n.did)
			}
		})
	}
}

// deletedVolumes reports whether a call deleted a volume: by its name, or a stack's with it.
func (f *fakeDocker) deletedVolumes() bool {
	return len(f.ran("volume rm")) > 0 || f.composed(" --volumes")
}

// A network the run has no need to see gone, held by another container, stops no start, uninstall
// or reset-db: a warning names both. It is an earlier release's, which no compose file names.
func TestANetworkThatNeedNotGoStopsNothing(t *testing.T) {
	t.Parallel()
	on := true
	for name, run := range map[string]func(e *env) error{
		"uninstall": func(e *env) error {
			return e.installer(func(o *Options) { o.Yes = true }).Uninstall(context.Background(), true)
		},
		"reset-db": func(e *env) error {
			return e.installer(func(o *Options) { o.Yes = true }).Reset(context.Background())
		},
		"--ipv6": func(e *env) error { return e.install(func(o *Options) { o.IPv6 = &on }) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := installed(t)
			e.docker.model = `{"name": "notes", "networks": {"default": {"name": "p_default"}}}`
			n := &heldNetwork{stale: true, oldOthers: []string{"proxy"}}
			e.docker.answer = func(a string) ([]byte, bool, error) {
				switch {
				case strings.HasPrefix(a, "network ls --filter ") && strings.Contains(a, IPv6Label):
					// p_old was the default network until a release renamed it.
					return []byte("n1|p_default|default|\nn2|p_old|default|\n"), true, nil
				case strings.HasPrefix(a, "volume ls --filter "):
					return []byte("v_postgres postgres\nv_uploads uploads\n"), true, nil
				}
				return n.answer(a)
			}
			if err := run(e); err != nil || !strings.Contains(e.log.String(), "warning: p_old is held by proxy") {
				t.Errorf("%v\n%s", err, e.log)
			}
			if name == "--ipv6" && len(n.downs) != 1 {
				t.Errorf("stopped %d times", len(n.downs))
			}
		})
	}
}

// uninstall --data deletes in one order: the containers and the networks, then the volumes, then
// the directory. A step that fails deletes nothing of the steps after it, and an uninstall again
// finishes, the volumes no compose file names (anonymous) of the first run's containers included.
func TestUninstallDataDeletesInOrder(t *testing.T) {
	t.Parallel()
	anon := strings.Repeat("ab", 32)
	for name, c := range map[string]struct {
		fails   string // the call that fails, once
		deleted bool   // a volume may be deleted before it
		says    string
	}{
		"nothing":           {"", true, ""},
		"the model":         {" config --format json", false, "engine gone"},
		"the containers":    {"ps --all --quiet --no-trunc", false, "engine gone"},
		"their volumes":     {"inspect --type container --format {{range .Mounts}}", false, "engine gone"},
		"the readers":       {"ps --all --filter label=com.docker.compose.project=", false, "engine gone"},
		"down":              {" down --remove-orphans", false, "engine gone"},
		"the networks":      {"network ls --quiet", false, "engine gone"},
		"a volume":          {"volume rm v_postgres", true, "engine gone"},
		"an anonymous one":  {"volume rm " + anon, true, "engine gone"},
		"the volumes' list": {"volume ls --format", true, "engine gone"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := installed(t)
			e.docker.model = `{"name": "notes", "networks": {"default": {"name": "p_default"}}, "volumes": {"postgres": {"name": "v_postgres"}, "shared": {"name": "site", "external": true}}}`
			containers, volumes, failed := true, []string{"site", "v_postgres", anon}, false
			e.docker.answer = func(a string) ([]byte, bool, error) {
				if c.fails != "" && !failed && (strings.HasPrefix(a, c.fails) || strings.HasPrefix(a, "compose") && strings.HasSuffix(a, c.fails)) {
					failed = true
					return nil, true, errors.New("engine gone")
				}
				drop := func(v string) { volumes = slices.DeleteFunc(volumes, func(w string) bool { return w == v }) }
				switch {
				case strings.HasPrefix(a, "ps --all --quiet --no-trunc --filter label=com.docker.compose.project="):
					if containers {
						return []byte("c1\n"), true, nil
					}
					return nil, true, nil
				case strings.HasPrefix(a, "inspect --type container --format {{range .Mounts}}"):
					return []byte("site v_postgres " + anon + " \n"), true, nil
				case strings.HasSuffix(a, " down --remove-orphans"):
					containers = false
					return nil, true, nil
				case strings.HasPrefix(a, "volume rm "):
					v := strings.TrimPrefix(a, "volume rm ")
					if !slices.Contains(volumes, v) {
						return nil, true, errors.New("no such volume: " + v)
					}
					drop(v)
					return nil, true, nil
				case strings.HasPrefix(a, "volume ls --format "):
					return []byte(strings.Join(volumes, "\n") + "\n"), true, nil
				}
				return nil, false, nil
			}
			e.docker.calls = nil
			uninstall := func() error {
				return e.installer(func(o *Options) { o.Yes = true }).Uninstall(context.Background(), true)
			}
			err := uninstall()
			if c.fails != "" {
				if err == nil || !strings.Contains(err.Error(), c.says) || !fileExists(filepath.Join(e.dir, envName)) || e.docker.deletedVolumes() && !c.deleted {
					t.Fatalf("%v, .env there: %v, volumes %v", err, fileExists(filepath.Join(e.dir, envName)), volumes)
				}
				if !c.deleted && len(volumes) != 3 {
					t.Fatalf("volumes %v", volumes)
				}
				err = uninstall()
			}
			if err != nil || !slices.Equal(volumes, []string{"site"}) || fileExists(e.dir) {
				t.Errorf("%v, volumes %v, the directory there: %v", err, volumes, fileExists(e.dir))
			}
		})
	}
}

// A dry run lists the anonymous volumes too, those an uninstall cut off recorded with them, and
// writes nothing.
func TestUninstallDryRunListsTheAnonymousVolumes(t *testing.T) {
	t.Parallel()
	held, cut := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	for name, recorded := range map[string]string{"none recorded": "", "one recorded": cut + "\n"} {
		e := installed(t)
		e.docker.model = `{"name": "notes", "volumes": {"postgres": {"name": "v_postgres"}}}`
		file := filepath.Join(e.dir, anonymousFile)
		want := "(v_postgres, and the anonymous " + held + ")"
		if recorded != "" {
			if err := os.WriteFile(file, []byte(recorded), 0o600); err != nil {
				t.Fatal(err)
			}
			want = "(v_postgres, and the anonymous " + held + ", " + cut + ")"
		}
		e.docker.answer = func(a string) ([]byte, bool, error) {
			switch {
			case strings.HasPrefix(a, "ps --all --quiet --no-trunc --filter label=com.docker.compose.project="):
				return []byte("c1\n"), true, nil
			case strings.HasPrefix(a, "inspect --type container --format {{range .Mounts}}"):
				return []byte("v_postgres " + held + " \n"), true, nil
			case strings.HasPrefix(a, "volume ls --format "):
				return []byte("v_postgres\n"), true, nil
			}
			return nil, false, nil
		}
		if err := e.installer(func(o *Options) { o.DryRun = true }).Uninstall(context.Background(), true); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(file)
		if !strings.Contains(e.log.String(), want) || string(raw) != recorded || fileExists(file) != (recorded != "") || len(e.docker.ran("volume rm")) != 0 {
			t.Errorf("%s: record %q\n%s", name, raw, e.log)
		}
	}
}

// Compose sees the services of the active profiles alone, so its down leaves the volumes and networks
// of a profile turned off since, or of an earlier release: uninstall removes those labelled with the
// install's project, with --data alone the volumes. Never one the compose files say is external, its
// service off or none, though the project's label is on it (an earlier release made it); nor
// another project's, though the compose file names it as the stack's; each that stays is said. What
// the files leave unknown keeps every one Compose does not name. No render turns every profile on.
func TestUninstallRemovesWhatADroppedProfileLeft(t *testing.T) {
	t.Parallel()
	const (
		vols = "abroad= archive=p other_v=other p_db=p p_relay=p p_stowage-update-db=p site=p taken=other"
		nets = "bridge p_default p_old p_out"
		file = `
services:
  db: { image: x, volumes: [db:/db, taken:/t] }
  relay: { image: x, profiles: [relay], volumes: [relay:/r] }
volumes:
  db: {}
  relay: {}
  taken: { name: taken }
  shared: { name: "${SITE:-site}", external: true }
  archive: { external: true }
networks:
  out: { name: "${COMPOSE_PROJECT_NAME}_out", external: true }
`
	)
	for name, c := range map[string]struct {
		data, dry bool
		front     string // the front's overlay, when another
		fails     string // the call that fails, once
		out       string // printed at the end; "" for a run that deletes no data
		err       string // what the run that fails says
		log       []string
		volumes   string // left at the end
		networks  string
	}{
		"kept": {volumes: "abroad archive other_v p_db p_relay p_stowage-update-db site taken", networks: "bridge p_out"},
		"--data": {data: true, volumes: "abroad archive other_v site taken", networks: "bridge p_out",
			out: "its data deleted\n",
			log: []string{"deleting the volume p_db\n", "deleting the volume p_stowage-update-db\n", "deleting the volume p_relay, the stack's, which no service it runs now names", "note: the volume archive stays (`docker volume rm archive` deletes it): the compose files say it is not the stack's (external)", "note: the volume site stays", "note: the volume taken stays (`docker volume rm taken` deletes it): it is the Compose project other's"}},
		"--dry-run": {dry: true, volumes: "abroad archive other_v p_db p_relay p_stowage-update-db site taken", networks: nets},
		"--dry-run --data": {data: true, dry: true, volumes: "abroad archive other_v p_db p_relay p_stowage-update-db site taken", networks: nets,
			log: []string{"and delete its volumes (p_db, p_relay, p_stowage-update-db) and ", "note: the volume site stays"}},
		"in use": {data: true, fails: "volume rm p_relay", volumes: "abroad archive other_v site taken", networks: "bridge p_out",
			err: "not all its data deleted (uninstall --data again finishes): the volume p_relay (`docker ps --all --filter volume=p_relay` lists the containers using it): engine gone"},
		"not listed": {data: true, fails: "volume ls --format", err: "listing the volumes: engine gone", volumes: "abroad archive other_v site taken", networks: "bridge p_out"},
		"a network that stays": {data: true, fails: "network rm p_old", log: []string{"warning: the network p_old stays (`docker network rm p_old` removes it): engine gone"},
			volumes: "abroad archive other_v site taken", networks: "bridge p_old p_out"},
		"external in the front's file": {data: true, front: "volumes: { relay: { name: p_relay, external: \"yes\" } }\n", volumes: "abroad archive other_v p_relay site taken", networks: "bridge p_out"},
		"external's old form":          {data: true, front: "volumes: { old: { external: { name: p_relay } } }\n", volumes: "abroad archive other_v p_relay site taken", networks: "bridge p_out"},
		"external: false":              {data: true, front: "volumes: { relay: { name: p_relay, external: false } }\n", volumes: "abroad archive other_v site taken", networks: "bridge p_out"},
		"a name not known": {data: true, front: "volumes: { x: { name: \"${NOWHERE:?}\", external: true } }\nnetworks: { y: { name: \"${NOWHERE}\", external: true } }\n", volumes: "abroad archive other_v p_relay site taken", networks: "bridge p_old p_out",
			out: "is uninstalled, its data deleted but for 1 volume that may not be its own\nkept: p_relay: `docker volume rm p_relay` deletes it\n",
			log: []string{"note: the volume p_relay stays (`docker volume rm p_relay` deletes it): it may be one the compose files say is not the stack's: the name of volumes.x is not known (${NOWHERE:?})", "warning: the network p_old stays (`docker network rm p_old` removes it): it may be one"}},
		"a file included": {data: true, front: "include: [other.yaml]\n", volumes: "abroad archive other_v p_relay site taken", networks: "bridge p_old p_out", out: "\nkept: p_relay: `docker volume rm p_relay` deletes it\n", log: []string{"includes other files"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := installed(t)
			project := get(e.readEnv(), "COMPOSE_PROJECT_NAME")
			for f, text := range map[string]string{"compose.yaml": strings.ReplaceAll(file, "${COMPOSE_PROJECT_NAME}", "p"), FrontCompose: cmp.Or(c.front, "services: {}\n")} {
				if err := os.WriteFile(filepath.Join(e.dir, f), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			volumes := map[string]string{} // its project's label
			for _, v := range strings.Fields(vols) {
				n, owner, _ := strings.Cut(v, "=")
				if owner == "p" {
					owner = project
				}
				volumes[n] = owner
			}
			networks := map[string]bool{}
			for _, n := range strings.Fields(nets) {
				networks[n] = true
			}
			failed, down := false, false
			e.docker.answer = func(a string) ([]byte, bool, error) {
				if c.fails != "" && !failed && strings.HasPrefix(a, c.fails) {
					failed = true
					return nil, true, errors.New("engine gone")
				}
				switch {
				case strings.Contains(a, " --profile "):
					t.Errorf("a render of a profile that is off: %s", a)
				case strings.HasSuffix(a, " config --format json"):
					return []byte(`{"name": "p", "volumes": {"db": {"name": "p_db"}, "taken": {"name": "taken"}}, "networks": {"default": {"name": "p_default"}}}`), true, nil
				case strings.HasSuffix(a, " down --remove-orphans"):
					down = true
					delete(networks, "p_default")
					return nil, true, nil
				case strings.HasPrefix(a, "network ls --quiet --filter label=com.docker.compose.project="+project):
					var out string
					for _, n := range sortedKeys(networks) {
						if n != "bridge" {
							out += n + "\n"
						}
					}
					return []byte(out), true, nil
				case strings.HasPrefix(a, "network inspect ") && strings.Contains(a, ".Containers"):
					_, ids, _ := strings.Cut(a, "{{end}} ")
					return []byte(strings.ReplaceAll(ids, " ", "\n") + "\n"), true, nil
				case strings.HasPrefix(a, "network rm "):
					delete(networks, strings.TrimPrefix(a, "network rm "))
					return nil, true, nil
				case a == `volume ls --format {{.Name}} {{.Label "com.docker.compose.project"}}`:
					var out string
					for _, v := range sortedKeys(volumes) {
						out += v + " " + volumes[v] + "\n"
					}
					return []byte(out), true, nil
				case strings.HasPrefix(a, "volume rm "):
					if !down {
						t.Errorf("%s before the stack is down", a)
					}
					delete(volumes, strings.TrimPrefix(a, "volume rm "))
					return nil, true, nil
				}
				return nil, false, nil
			}
			run := func() error {
				return e.installer(func(o *Options) { o.Yes, o.DryRun = true, c.dry }).Uninstall(context.Background(), c.data)
			}
			err := run()
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) || !fileExists(filepath.Join(e.dir, envName)) {
					t.Fatalf("%v, .env there: %v", err, fileExists(filepath.Join(e.dir, envName)))
				}
				err = run()
			}
			v, n := strings.Join(sortedKeys(volumes), " "), strings.Join(sortedKeys(networks), " ")
			if err != nil || v != c.volumes || n != c.networks {
				t.Errorf("%v, volumes %s, networks %s\n%s", err, v, n, e.log)
			}
			for _, want := range c.log {
				if !strings.Contains(e.log.String(), want) {
					t.Errorf("no %q in\n%s", want, e.log)
				}
			}
			if out := e.out.String(); !strings.HasSuffix(out, c.out) {
				t.Errorf("printed %q", out)
			}
			if fileExists(e.dir) != (c.dry || !c.data) {
				t.Errorf("the directory there: %v", fileExists(e.dir))
			}
		})
	}
}
