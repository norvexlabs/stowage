package install

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"text/template"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/tune"
)

// engineState is what an overlap reads of the engine: each service's containers, as inspect
// renders them (id|name|state|exit|health|hash|image|volumes), and its configuration's digest. Every image
// is sha256:img. The overlap's `up` fails with upErr, and adds api's new1.
type engineState struct {
	containers map[string][]string
	hash       map[string]string
	upErr      error
	answer     func(a string) ([]byte, bool, error) // answers a call first, when it does
	// joins are the engine's other containers as the join check reads them
	// (id|name|network|pid|ipc|volumes_from|links); one of id gone was removed since it was listed,
	// one of id busy does not read.
	joins []string
	// news are new1's states as an `up` without --wait leaves it, one more each time it is read
	// (the last stays).
	news []string
}

func (e *engineState) docker(cfg string) *fakeDocker {
	f := &fakeDocker{}
	byID := map[string]string{}
	for _, cs := range e.containers {
		for _, c := range cs {
			id, _, _ := strings.Cut(c, "|")
			byID[id] = c
		}
	}
	f.answer = func(a string) ([]byte, bool, error) {
		args := strings.Fields(a)
		if e.answer != nil {
			if out, ok, err := e.answer(a); ok {
				return out, ok, err
			}
		}
		last := args[len(args)-1]
		switch {
		case strings.HasSuffix(a, " config --format json"):
			return []byte(cfg), true, nil
		case strings.Contains(a, " ps --all --quiet "):
			var ids []string
			for _, c := range e.containers[last] {
				id, _, _ := strings.Cut(c, "|")
				ids = append(ids, id)
			}
			return []byte(strings.Join(ids, "\n")), true, nil
		case strings.HasSuffix(a, " config --hash *"):
			var out string
			for _, name := range slices.Sorted(maps.Keys(e.hash)) {
				out += name + " " + e.hash[name] + "\n"
			}
			return []byte(out), true, nil
		case strings.HasPrefix(a, "image inspect --format {{.Id}} "):
			return []byte(strings.Repeat("sha256:img\n", len(args)-4)), true, nil
		case strings.HasPrefix(a, "ps --all --no-trunc --format {{.ID}}|"):
			var out string
			listed := map[string]bool{}
			for _, name := range slices.Sorted(maps.Keys(e.containers)) {
				for _, c := range e.containers[name] {
					id, _, _ := strings.Cut(c, "|")
					listed[id] = true
					out += id + "|" + name + "\n"
				}
			}
			for _, j := range e.joins {
				if id, _, _ := strings.Cut(j, "|"); !listed[id] {
					out += id + "|\n"
				}
			}
			return []byte(out), true, nil
		case strings.HasPrefix(a, "inspect --type container --format ") && strings.Contains(a, "HostConfig.NetworkMode"):
			var out, failed []string
			for _, j := range e.joins {
				id, _, _ := strings.Cut(j, "|")
				switch {
				case !slices.Contains(args, id):
				case id == "gone":
					failed = append(failed, "Error: No such object: gone")
				case id == "busy":
					failed = append(failed, "Cannot connect to the Docker daemon")
				default:
					out = append(out, j)
				}
			}
			for _, id := range args {
				if c, ok := byID[id]; ok && !slices.ContainsFunc(e.joins, func(j string) bool { return strings.HasPrefix(j, id+"|") }) {
					out = append(out, strings.Join(strings.SplitN(c, "|", 3)[:2], "|")+"|p_default||||")
				}
			}
			if len(failed) > 0 { // what it found, and an error a line, as docker inspect does
				return []byte(strings.Join(out, "\n") + "\n"), true, errors.New(strings.Join(failed, "\n"))
			}
			return []byte(strings.Join(out, "\n") + "\n"), true, nil
		case strings.HasPrefix(a, "inspect --type container --format "):
			var out []string
			for _, id := range args {
				if c, ok := byID[id]; ok {
					out = append(out, c)
				}
			}
			if slices.Contains(args, "new1") && len(e.news) > 1 {
				e.news = e.news[1:]
				byID["new1"] = e.news[0]
			}
			return []byte(strings.Join(out, "\n") + "\n"), true, nil
		case strings.Contains(a, " up --detach --no-deps --no-recreate --pull never --scale "):
			// The new container its states (news) give, else one healthy at once.
			e.containers[last] = append(e.containers[last], "new1")
			byID["new1"] = "new1|/p-new1|running|0|healthy|h2|sha256:img|"
			if len(e.news) > 0 {
				byID["new1"] = e.news[0]
			}
			return nil, true, e.upErr
		case strings.HasPrefix(a, "kill "):
			return nil, true, nil
		case strings.HasPrefix(a, "stop "), strings.HasPrefix(a, "rm "):
			return nil, true, nil
		}
		return nil, false, nil
	}
	return f
}

// modelOf is the stack `docker compose config` renders: project p, base with over's keys laid over
// it, every service on the default network unless it says otherwise.
func modelOf(t *testing.T, base, over string) *composeModel {
	t.Helper()
	read := func(s string) map[string]any {
		var v map[string]any
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	var lay func(a, b map[string]any)
	lay = func(a, b map[string]any) {
		for k, v := range b {
			av, aok := a[k].(map[string]any)
			if bv, ok := v.(map[string]any); ok && aok {
				lay(av, bv)
			} else {
				a[k] = v
			}
		}
	}
	doc := map[string]any{"name": "p", "services": map[string]any{}, "networks": map[string]any{"default": map[string]any{"name": "p_default"}}}
	lay(doc, read(base))
	lay(doc, read(over))
	for _, v := range doc["services"].(map[string]any) {
		svc := v.(map[string]any)
		if svc["network_mode"] == nil && svc["networks"] == nil {
			svc["networks"] = map[string]any{"default": nil}
		}
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var m composeModel
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return &m
}

// cameUpWith records the networks of m as a start of in that came up did, and takes the record.
func (in *Installer) cameUpWith(t *testing.T, m *composeModel) {
	t.Helper()
	run, err := in.runStack(m)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(run.networks)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(in.path(NetworksFile), append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := in.takeNetworks(); err != nil {
		t.Fatal(err)
	}
}

// engine is the calls an overlap made of the engine, but its reads.
func (f *fakeDocker) engine() []string {
	var out []string
	for _, c := range f.calls {
		a := strings.Join(c.Args, " ")
		if i := strings.Index(a, " up "); i >= 0 {
			a = a[i+1:]
		}
		if strings.HasPrefix(a, "up ") || strings.HasPrefix(a, "stop ") || strings.HasPrefix(a, "rm ") || strings.HasPrefix(a, "kill ") {
			out = append(out, a)
		}
	}
	return out
}

// A start-first service whose running container differs from what the start runs gets its new
// container beside the old one, which stops (its grace period, Docker's own) and goes once the new
// is healthy; one that differs in nothing is left; a new container that fails is removed and the
// old one serves on; one that none runs is the stack's start's; and the stack's start replaces it
// stop-first when the overlap could not keep it serving or would start it against what the start
// changes.
func TestAStartFirstServiceOverlaps(t *testing.T) {
	t.Parallel()
	const model = `{"services": {"api": {"image": "reg/api:2", "depends_on": {"db": {}}, "volumes": [{"type": "volume", "source": "data"}]},
		"db": {"image": "reg/db:1", "depends_on": {"init": {"condition": "service_completed_successfully"}}}, "init": {"image": "reg/init:1"}}, "volumes": {"data": {"name": "p_data"}}}`
	const cfg = `{"services": {"api": {}}}`
	const oldAPI = "old1|/p-old1|running|0|healthy|h1|sha256:img|p_data,"
	deps := func() map[string][]string {
		return map[string][]string{"api": {oldAPI}, "db": {"db1|/p-db1|running|0||d1|sha256:img|"}, "init": {"init1|/p-init1|exited|0||i1|sha256:img|"}}
	}
	hashes := map[string]string{"api": "h2", "db": "d1", "init": "i1"}
	environ := []string{"COMPOSE_PROJECT_NAME=p"}
	unjudged := false
	run := func(e *engineState, cfg string, fresh ...string) (*fakeDocker, string, error) {
		r := testRelease(t, "1.0.0")
		r.Spec.Services = map[string]spec.Service{"api": {Update: spec.UpdateStartFirst}, "gone": {Update: spec.UpdateStartFirst}}
		r.Spec.Inputs = append(r.Spec.Inputs, spec.Input{Key: "SMTP_PASSWORD", Secret: true}, spec.Input{Key: "PIN", Secret: true})
		r.Spec.Front.TLSModes = append(r.Spec.Front.TLSModes, "dns-cloudflare")
		var log bytes.Buffer
		f := e.docker(cfg)
		in := &Installer{R: r, O: Options{Dir: t.TempDir(), Docker: f, Log: &log}, unjudged: unjudged}
		in.cameUpWith(t, modelOf(t, model, "{}"))
		err := in.startFirst(context.Background(), environ, modelOf(t, model, cfg), fresh)
		return f, log.String(), err
	}
	up := "up --detach --no-deps --no-recreate --pull never --scale api=2 api"
	f, log, err := run(&engineState{containers: deps(), hash: hashes}, cfg)
	if err != nil || !slices.Equal(f.engine(), []string{up, "stop old1", "rm old1"}) || !strings.Contains(log, "the new container is healthy, the old one stopped") {
		t.Errorf("a changed configuration: %v, ran %q, logged %s", err, f.engine(), log)
	}
	// An unjudged start (the install awaits its data) judges no new container: stop-first.
	unjudged = true
	f, log, err = run(&engineState{containers: deps(), hash: hashes}, cfg)
	if err != nil || len(f.engine()) != 0 || !strings.Contains(log, "services.api.update: the install awaits its data, and no start judges a new container's health before the wait ends, so this start replaces it stop-first") {
		t.Errorf("an unjudged start: %v, ran %q, logged %s", err, f.engine(), log)
	}
	unjudged = false
	c := deps()
	c["api"] = []string{"old1|/p-old1|running|0|healthy|h2|sha256:other|"}
	if f, _, err := run(&engineState{containers: c, hash: hashes}, cfg); err != nil || !slices.Equal(f.engine(), []string{up, "stop old1", "rm old1"}) {
		t.Errorf("a changed image: %v, ran %q", err, f.engine())
	}
	same := maps.Clone(hashes)
	same["api"] = "h1"
	if f, _, err := run(&engineState{containers: deps(), hash: same}, cfg); err != nil || len(f.engine()) != 0 {
		t.Errorf("unchanged: %v, ran %q", err, f.engine())
	}
	c = deps()
	delete(c, "api")
	if f, _, err := run(&engineState{containers: c, hash: hashes}, cfg); err != nil || len(f.engine()) != 0 {
		t.Errorf("none: %v, ran %q", err, f.engine())
	}
	f, _, err = run(&engineState{containers: deps(), hash: hashes, upErr: errors.New("unhealthy")}, cfg)
	if err == nil || !strings.Contains(err.Error(), "services.api: its new container did not become healthy beside the old one, which serves on: unhealthy") ||
		!slices.Equal(f.engine(), []string{up, "rm --force new1"}) {
		t.Errorf("a new container that fails: %v, ran %q", err, f.engine())
	}
	// Its last lines, read before it goes, are the error's; none, nothing more.
	logs := func(a string) ([]byte, bool, error) {
		if a == "logs --tail 20 new1" {
			return []byte("starting\nFEED_SOURCES: not an address\n"), true, nil
		}
		return nil, false, nil
	}
	f, _, err = run(&engineState{containers: deps(), hash: hashes, upErr: errors.New("unhealthy"), answer: logs}, cfg)
	var sf successorFailed
	if err == nil || !errors.As(err, &sf) || !strings.HasSuffix(err.Error(), "which serves on: unhealthy; its last lines (docker logs --tail 20), the container removed:\n  | starting\n  | FEED_SOURCES: not an address") {
		t.Errorf("a failed new container's log: %v", err)
	}
	// A secret of the install the new container printed is never quoted: neither a generated
	// secret nor a secret input; another value is.
	// The front's own secret input (the Cloudflare token) too; a value under 4 bytes never is.
	environ = []string{"SESSION_SECRET=s3cr3t-session", "ADMIN_EMAIL=admin@example.org", "SMTP_PASSWORD=pw-input-9",
		"STOWAGE_TLS_MODE=dns-cloudflare", CloudflareTokenVar + "=cf-token-0123", "PIN=x"}
	secretLogs := func(a string) ([]byte, bool, error) {
		if a == "logs --tail 20 new1" {
			return []byte("key s3cr3t-session for admin@example.org\nsmtp pw-input-9\ndns cf-token-0123 x\n"), true, nil
		}
		return nil, false, nil
	}
	_, _, err = run(&engineState{containers: deps(), hash: hashes, upErr: errors.New("unhealthy"), answer: secretLogs}, cfg)
	if err == nil || !strings.HasSuffix(err.Error(), "  | key <redacted> for admin@example.org\n  | smtp <redacted>\n  | dns <redacted> x") {
		t.Errorf("a secret in the log: %v", err)
	}
	environ = []string{"COMPOSE_PROJECT_NAME=p"}
	// Nothing quoted: compose's logs are still where to look, the plain error.
	_, _, err = run(&engineState{containers: deps(), hash: hashes, upErr: errors.New("unhealthy")}, cfg)
	if errors.As(err, &sf) {
		t.Errorf("a failed new container without a log: %v", err)
	}
	// Its removal refused: the container stays, and the error says so.
	logsRm := func(a string) ([]byte, bool, error) {
		if a == "rm --force new1" {
			return nil, true, errors.New("daemon timeout")
		}
		return logs(a)
	}
	if _, _, err := run(&engineState{containers: deps(), hash: hashes, upErr: errors.New("unhealthy"), answer: logsRm}, cfg); err == nil || !strings.Contains(err.Error(), "its last lines (docker logs --tail 20), a new container left (see the warning):") || errors.As(err, &sf) {
		t.Errorf("a failed new container that stays: %v", err)
	}
	var order []string
	for _, c := range f.calls {
		if a := strings.Join(c.Args, " "); a == "logs --tail 20 new1" || a == "rm --force new1" {
			order = append(order, a)
		}
	}
	if !slices.Equal(order, []string{"logs --tail 20 new1", "rm --force new1"}) {
		t.Errorf("read after its removal: %q", order)
	}
	with := func(service string, cs ...string) map[string][]string {
		c := deps()
		c[service] = cs
		return c
	}
	for _, c := range []struct {
		cfg, fresh string
		containers map[string][]string
		why        string
	}{
		{`{"services": {"api": {"ports": [{"target": 80, "published": "8080"}]}}}`, "", deps(), "its ports are published from its own network"},
		{`{"services": {"api": {"container_name": "api"}}}`, "", deps(), "its container has a fixed name"},
		{`{"services": {"api": {"networks": {"default": {"ipv4_address": "172.30.0.5"}}}}}`, "", deps(), "its container has a fixed address"},
		{`{"services": {"api": {"mac_address": "02:42:ac:11:00:02"}}}`, "", deps(), "its container has a fixed address"},
		{`{"services": {"api": {"network_mode": "service:vpn"}}}`, "", deps(), "it runs in another's network namespace"},
		{`{"services": {"api": {}, "side": {"pid": "service:api"}}}`, "", deps(), "side joins its namespaces, mounts its volumes or links to it"},
		{`{"services": {"api": {}, "side": {"volumes_from": ["api:ro"]}}}`, "", deps(), "side joins its namespaces, mounts its volumes or links to it"},
		{cfg, "p_data", deps(), "a volume it mounts awaits its uid"},
		{cfg, "", with("api", oldAPI, "old2|/p-old2|exited|0||h1|sha256:img|"), "it has 2 containers"},
		{cfg, "", with("api", "old1|/p-old1|restarting|0||h1|sha256:img|"), "its container is not running"},
		{cfg, "", with("api", "old1|/p-old1|running|0|unhealthy|h1|sha256:img|"), "its container is not healthy"},
		{cfg, "", with("api", "old1|/p-old1|running|0|healthy|h1|sha256:img|p_data,"+strings.Repeat("ab", 32)+","), "it has an anonymous volume, which only a recreate keeps"},
		{cfg, "", with("init"), "this start makes or changes its dependency init, or finds it not serving"},
		{cfg, "", with("db", "db1|/p-db1|running|0||d0|sha256:img|"), "this start makes or changes its dependency db, or finds it not serving"},
		{cfg, "", with("init", "init1|/p-init1|exited|1||i1|sha256:img|"), "this start makes or changes its dependency init, or finds it not serving"},
		{cfg, "", with("init", "init1|/p-init1|running|0||i1|sha256:img|"), "this start makes or changes its dependency init, or finds it not serving"},
		{cfg, "", with("db", "db1|/p-db1|exited|0||d1|sha256:img|"), "this start makes or changes its dependency db, or finds it not serving"},
		{cfg, "", with("db", "db1|/p-db1|running|0|starting|d1|sha256:img|"), "this start makes or changes its dependency db, or finds it not serving"},
		{`{"services": {"api": {}}, "networks": {"default": {"driver_opts": {"com.docker.network.driver.mtu": "1400"}}}}`, "", deps(), "this start makes or changes the network default, which it or a service it depends on joins"},
	} {
		f, log, err := run(&engineState{containers: c.containers, hash: hashes}, c.cfg, c.fresh)
		if err != nil || len(f.engine()) != 0 || !strings.Contains(log, "services.api.update: "+c.why+", so this start replaces it stop-first") {
			t.Errorf("%s: %v, ran %q, logged %s", c.why, err, f.engine(), log)
		}
	}
	if f, _, err := run(&engineState{containers: deps(), hash: hashes}, `{"services": {"api": {"network_mode": "host", "ports": [{"target": 80}]}}}`); err != nil || len(f.engine()) != 3 {
		t.Errorf("on the host's network: %v, ran %q", err, f.engine())
	}
	// A running container the engine records in the old one's namespace replaces it stop-first.
	if f, log, err := run(&engineState{containers: deps(), hash: hashes, joins: []string{"s1|/side|container:old1||||"}}, cfg); err != nil || len(f.engine()) != 0 ||
		!strings.Contains(log, "services.api.update: the container side joins its container's namespaces, mounts its volumes or links to it, so this start replaces it stop-first") {
		t.Errorf("a container joining the old one: %v, ran %q, logged %s", err, f.engine(), log)
	}
	// A one-shot dependency (db waits for init to complete) that exited 0, and one of several
	// containers, serve.
	c = deps()
	c["init"] = []string{"init1|/p-init1|exited|0||i1|sha256:img|"}
	c["db"] = []string{"db1|/p-db1|running|0||d1|sha256:img|", "db2|/p-db2|running|0||d1|sha256:img|"}
	if f, _, err := run(&engineState{containers: c, hash: hashes}, cfg); err != nil || len(f.engine()) != 3 {
		t.Errorf("dependencies that serve: %v, ran %q", err, f.engine())
	}
	// An unchanged service is left whatever its state, and nothing is logged.
	c = deps()
	c["api"] = []string{"old1|/p-old1|running|0|starting|h2|sha256:img|"}
	if f, log, err := run(&engineState{containers: c, hash: hashes}, `{"services": {"api": {"container_name": "api"}}}`); err != nil || len(f.engine()) != 0 || log != "" {
		t.Errorf("unchanged and starting: %v, ran %q, logged %s", err, f.engine(), log)
	}
	// An image it cannot read, and a container it cannot read, fail the start.
	failImage := func(a string) ([]byte, bool, error) {
		return nil, strings.HasPrefix(a, "image inspect "), errors.New("no such image")
	}
	if _, _, err := run(&engineState{containers: deps(), hash: hashes, answer: failImage}, cfg); err == nil || !strings.Contains(err.Error(), "services.api: its image reg/api:2: no such image") {
		t.Errorf("an image it cannot read: %v", err)
	}
	short := func(a string) ([]byte, bool, error) {
		return []byte("old1|running\n"), strings.HasPrefix(a, "inspect "), nil
	}
	if _, _, err := run(&engineState{containers: deps(), hash: hashes, answer: short}, cfg); err == nil || !strings.Contains(err.Error(), `reading its containers: "old1|running\n"`) {
		t.Errorf("a container it cannot read: %v", err)
	}
	// Start-first services are overlapped dependencies first: auth, which api depends on, then api.
	var both composeModel
	if err := json.Unmarshal([]byte(`{"services": {"api": {"depends_on": {"auth": {}}}, "auth": {}, "zz": {}}}`), &both); err != nil {
		t.Fatal(err)
	}
	if got := dependencyOrder(&both, []string{"api", "auth", "zz"}); !slices.Equal(got, []string{"auth", "api", "zz"}) {
		t.Errorf("order %v", got)
	}
	// A dependency is a one-shot only when every service of the closure depending on it waits for
	// it to complete.
	var mixed composeModel
	if err := json.Unmarshal([]byte(`{"services": {"api": {"depends_on": {"x": {"condition": "service_healthy"}, "y": {}}},
		"y": {"depends_on": {"x": {"condition": "service_completed_successfully"}, "z": {"condition": "service_completed_successfully"}}}, "x": {}, "z": {}}}`), &mixed); err != nil {
		t.Fatal(err)
	}
	if got := dependencies(&mixed, "api"); !maps.Equal(got, map[string]bool{"x": false, "y": false, "z": true}) {
		t.Errorf("dependencies %v", got)
	}
}

// With update_signal, the new container starts without waiting, the old one is sent the signal
// once the new one runs, and the old one stops once the new one is healthy; a new one that ends
// or turns unhealthy is removed, the old one sent the signal or not as far as the new one ran.
func TestAnUpdateSignalTellsTheOldContainerToGo(t *testing.T) {
	overlapPoll = time.Millisecond
	t.Cleanup(func() { overlapPoll = 500 * time.Millisecond })
	const model = `{"services": {"api": {"image": "reg/api:2"}}}`
	run := func(news ...string) (*fakeDocker, string, error) {
		r := testRelease(t, "1.0.0")
		r.Spec.Services = map[string]spec.Service{"api": {Update: spec.UpdateStartFirst, UpdateSignal: "SIGUSR2"}}
		var log bytes.Buffer
		e := &engineState{containers: map[string][]string{"api": {"old1|/p-old1|running|0|healthy|h1|sha256:img|"}}, hash: map[string]string{"api": "h2"}, news: news}
		f := e.docker(`{"services": {"api": {}}}`)
		in := &Installer{R: r, O: Options{Dir: t.TempDir(), Docker: f, Log: &log}}
		m := modelOf(t, model, "{}")
		in.cameUpWith(t, m)
		err := in.startFirst(context.Background(), []string{"COMPOSE_PROJECT_NAME=p"}, m, nil)
		return f, log.String(), err
	}
	const (
		up      = "up --detach --no-deps --no-recreate --pull never --scale api=2 api"
		kill    = "kill --signal SIGUSR2 old1"
		created = "new1|/p-new1|created|0||h2|sha256:img|"
		start   = "new1|/p-new1|running|0|starting|h2|sha256:img|"
		healthy = "new1|/p-new1|running|0|healthy|h2|sha256:img|"
	)
	f, log, err := run(created, start, start, healthy)
	if err != nil || !slices.Equal(f.engine(), []string{up, kill, "stop old1", "rm old1"}) ||
		!strings.Contains(log, "services.api: the new container runs: SIGUSR2 sent to the old one (update_signal)") {
		t.Errorf("a new container that becomes healthy: %v, ran %q, logged %s", err, f.engine(), log)
	}
	if f, _, err := run("new1|/p-new1|running|0||h2|sha256:img|"); err != nil || !slices.Equal(f.engine(), []string{up, kill, "stop old1", "rm old1"}) {
		t.Errorf("a new container without a healthcheck: %v, ran %q", err, f.engine())
	}
	f, _, err = run(start, "new1|/p-new1|running|0|unhealthy|h2|sha256:img|")
	if err == nil || !strings.Contains(err.Error(), "services.api: its new container did not become healthy beside the old one, which was sent SIGUSR2 (update_signal) and serves on as far as the app keeps serving after it: its new container /p-new1 is unhealthy") ||
		!slices.Equal(f.engine(), []string{up, kill, "rm --force new1"}) {
		t.Errorf("a new container that turns unhealthy: %v, ran %q", err, f.engine())
	}
	f, _, err = run(created, "new1|/p-new1|exited|1||h2|sha256:img|")
	if err == nil || !strings.Contains(err.Error(), "beside the old one, which serves on: its new container /p-new1 is exited (exit code 1)") || !slices.Equal(f.engine(), []string{up, "rm --force new1"}) {
		t.Errorf("a new container that ends before it runs: %v, ran %q", err, f.engine())
	}
}

// overlapRun runs startFirst on api, start-first with svc's update keys, its old container old1
// running healthy and new1 taking the states news; answer answers a call first, when it does.
func overlapRun(t *testing.T, svc spec.Service, answer func(a string) ([]byte, bool, error), news ...string) (*fakeDocker, string, error) {
	t.Helper()
	m := modelOf(t, `{"services": {"api": {"image": "reg/api:2"}}}`, "{}")
	r := testRelease(t, "1.0.0")
	svc.Update = spec.UpdateStartFirst
	r.Spec.Services = map[string]spec.Service{"api": svc}
	var log bytes.Buffer
	e := &engineState{containers: map[string][]string{"api": {"old1|/p-old1|running|0|healthy|h1|sha256:img|"}}, hash: map[string]string{"api": "h2"}, news: news, answer: answer}
	f := e.docker(`{"services": {"api": {}}}`)
	in := &Installer{R: r, O: Options{Dir: t.TempDir(), Docker: f, Log: &log}}
	in.cameUpWith(t, m)
	// A wait the change under test leaves unbounded ends the test, not the suite.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := in.startFirst(ctx, nil, m, nil)
	return f, log.String(), err
}

// tarOf is the archive `docker cp <container>:<dir> -` writes of a directory holding one empty
// file name (<dir's base>/<file>) modified at mod.
func tarOf(t *testing.T, name string, mod time.Time) []byte {
	t.Helper()
	return tarOfContent(t, name, mod, "")
}

// tarOfContent is the archive of a directory holding one file of content modified at mod, beside
// another file the app wrote; name "" is the directory without the file.
func tarOfContent(t *testing.T, name string, mod time.Time, content string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	dir, _, _ := strings.Cut(name, "/")
	if name == "" {
		dir = "hand"
	}
	for _, h := range []tar.Header{
		{Name: dir + "/", Mode: 0o755, ModTime: mod, Typeflag: tar.TypeDir},
		{Name: dir + "/other", Mode: 0o644, ModTime: mod, Typeflag: tar.TypeReg},
	} {
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
	}
	if name != "" {
		if err := w.WriteHeader(&tar.Header{Name: name, Mode: 0o644, ModTime: mod, Typeflag: tar.TypeReg, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// With update_ready, the old container is sent update_signal only once the new one holds that file
// in update_socket as it was not before the new one started (none, or another than an earlier
// overlap's, read through the old container); a new one that never writes it in readyWait, or ends
// first, is removed and the old one is never signalled.
func TestAnUpdateReadyFileHoldsTheSignal(t *testing.T) {
	overlapPoll = time.Millisecond
	t.Cleanup(func() { overlapPoll = 500 * time.Millisecond; readyWait = 10 * time.Minute })
	svc := spec.Service{UpdateSocket: "/run/hand", UpdateSignal: "SIGUSR2", UpdateReady: "ready"}
	const (
		up      = "up --detach --no-deps --no-recreate --pull never --scale api=2 api"
		kill    = "kill --signal SIGUSR2 old1"
		start   = "new1|/p-new1|running|0|starting|h2|sha256:img|"
		healthy = "new1|/p-new1|running|0|healthy|h2|sha256:img|"
	)
	// missing is the directory without the file; a failed copy tells no absence, whatever the
	// engine's wording.
	missing := tarOfContent(t, "", time.Time{}, "")
	// mounts is where old1 mounts the update volume ("" none).
	mounts := "/run/hand"
	// answer answers the old container's read of the directory with old, and the new one's with
	// news in turn, the last again; nil is a file not there.
	answer := func(old []byte, oldErr error, news ...[]byte) func(a string) ([]byte, bool, error) {
		return func(a string) ([]byte, bool, error) {
			switch a {
			case "inspect --type container --format {{json .Mounts}} old1":
				if mounts == "" {
					return []byte(`[{"Type":"volume","Name":"p_other","Destination":"/data"}]` + "\n"), true, nil
				}
				return []byte(`[{"Type":"bind","Name":"","Destination":"/etc/x"},{"Type":"volume","Name":"p_stowage-update-api","Destination":"` + mounts + `"}]` + "\n"), true, nil
			case "cp old1:" + mounts + " -":
				if oldErr != nil {
					return nil, true, oldErr
				}
				if old == nil {
					return missing, true, nil
				}
				return old, true, nil
			case "cp new1:/run/hand -":
				out := news[0]
				if len(news) > 1 {
					news = news[1:]
				}
				if out == nil {
					return missing, true, nil
				}
				return out, true, nil
			}
			return nil, false, nil
		}
	}
	// signalledAfter is the new container's reads of the file before the old one was signalled; -1
	// when it never was.
	signalledAfter := func(f *fakeDocker) int {
		reads := 0
		for _, c := range f.calls {
			switch a := strings.Join(c.Args, " "); {
			case a == "cp new1:/run/hand -":
				reads++
			case a == kill:
				return reads
			}
		}
		return -1
	}
	t0 := time.Date(2026, 10, 31, 10, 0, 0, 0, time.UTC)
	stale, fresh := tarOf(t, "hand/ready", t0), tarOf(t, "hand/ready", t0.Add(time.Second))
	// An earlier overlap's file: the signal waits for one that differs.
	f, log, err := overlapRun(t, svc, answer(stale, nil, nil, stale, fresh), start, healthy)
	if err != nil || !slices.Equal(f.engine(), []string{up, kill, "stop old1", "rm old1"}) || signalledAfter(f) != 3 ||
		!strings.Contains(log, "services.api: the new container wrote /run/hand/ready (update_ready)") {
		t.Errorf("a new container that writes the file: %v, ran %q, signalled after %d reads, logged %s", err, f.engine(), signalledAfter(f), log)
	}
	// None before: any file the new one holds is its own, whatever its time (an earlier one's
	// included: the clocks are not compared).
	f, _, err = overlapRun(t, svc, answer(nil, nil, nil, stale), start, healthy)
	if err != nil || signalledAfter(f) != 2 {
		t.Errorf("none before: %v, signalled after %d reads", err, signalledAfter(f))
	}
	// The same time (whole seconds, or a copy keeping it), another content: written.
	same := tarOfContent(t, "hand/ready", t0, "2")
	f, _, err = overlapRun(t, svc, answer(tarOfContent(t, "hand/ready", t0, "1"), nil, tarOfContent(t, "hand/ready", t0, "1"), same), start, healthy)
	if err != nil || signalledAfter(f) != 2 {
		t.Errorf("another content at the same time: %v, signalled after %d reads", err, signalledAfter(f))
	}
	// An earlier release's update_socket elsewhere: the old container's mount is read.
	mounts = "/run/old"
	f, _, err = overlapRun(t, svc, answer(tarOf(t, "old/ready", t0), nil, stale, fresh), start, healthy)
	if err != nil || signalledAfter(f) != 2 {
		t.Errorf("the volume at another directory: %v, signalled after %d reads", err, signalledAfter(f))
	}
	// An old container without the volume: no handoff to make, stop-first.
	mounts = ""
	f, log, err = overlapRun(t, svc, answer(nil, nil, fresh), start, healthy)
	if err != nil || len(f.engine()) != 0 || !strings.Contains(log, "services.api.update: its old container does not mount the update_socket volume (no socket to hand over), so this start replaces it stop-first") {
		t.Errorf("no volume: %v, ran %q, logged %s", err, f.engine(), log)
	}
	// So without update_ready too: the signal would ask for a handoff it cannot make.
	noReady := svc
	noReady.UpdateReady = ""
	if f, log, err := overlapRun(t, noReady, answer(nil, nil), start, healthy); err != nil || len(f.engine()) != 0 || !strings.Contains(log, "does not mount the update_socket volume (no socket to hand over), so this start replaces it stop-first") {
		t.Errorf("no volume, no update_ready: %v, ran %q, logged %s", err, f.engine(), log)
	}
	// A volume of the name's suffix, another project's: not the service's.
	mounts = "/run/hand"
	if f, log, err := overlapRun(t, svc, func(a string) ([]byte, bool, error) {
		if a == "inspect --type container --format {{json .Mounts}} old1" {
			return []byte(`[{"Type":"volume","Name":"q_stowage-update-api","Destination":"/run/hand"}]`), true, nil
		}
		return answer(nil, nil, fresh)(a)
	}, start, healthy); err != nil || len(f.engine()) != 0 || !strings.Contains(log, "stop-first") {
		t.Errorf("another project's volume: %v, ran %q, logged %s", err, f.engine(), log)
	}
	// The old container's read failing otherwise (a connection's error naming a missing socket
	// included): the overlap does not start.
	f, log, err = overlapRun(t, svc, answer(nil, errors.New("error during connect: dial unix /run/docker.sock: connect: no such file or directory")), start)
	if err == nil || err.Error() != "services.api: before its new container starts, which it does not: reading /run/hand/ready (update_ready) through its old container: error during connect: dial unix /run/docker.sock: connect: no such file or directory" || len(f.engine()) != 0 || strings.Contains(log, "stop-first") {
		t.Errorf("an old read failing: %v, ran %q, logged %s", err, f.engine(), log)
	}
	// So does Docker's answer for a missing path: the directory the old container mounts the
	// volume at is there, and a failed copy of it tells no absence, whatever its wording.
	if f, _, err := overlapRun(t, svc, answer(nil, errors.New("Error response from daemon: Could not find the file /run/hand in container old1")), start); err == nil || !strings.Contains(err.Error(), "before its new container starts, which it does not: reading /run/hand/ready (update_ready) through its old container: Error response from daemon: Could not find the file") || len(f.engine()) != 0 {
		t.Errorf("the engine's missing path: %v, ran %q", err, f.engine())
	}
	readyWait = 20 * time.Millisecond
	f, _, err = overlapRun(t, svc, answer(stale, nil, stale), start)
	if err == nil || !strings.Contains(err.Error(), "which serves on: its new container /p-new1 did not write /run/hand/ready (update_ready) within 20ms") ||
		!slices.Equal(f.engine(), []string{up, "rm --force new1"}) {
		t.Errorf("a new container that never writes it: %v, ran %q", err, f.engine())
	}
	readyWait = 10 * time.Minute
	f, _, err = overlapRun(t, svc, answer(nil, nil, nil), start, start, "new1|/p-new1|exited|1||h2|sha256:img|")
	if err == nil || !strings.Contains(err.Error(), "which serves on: its new container /p-new1 is exited (exit code 1)") ||
		!slices.Equal(f.engine(), []string{up, "rm --force new1"}) {
		t.Errorf("a new container that ends during its setup: %v, ran %q", err, f.engine())
	}
}

// A new container that ends with update_decline_status before the old one is signalled declines
// the overlap: it is removed and the stack's start replaces the service stop-first, with or
// without update_signal; another status, or one after the signal, fails the start.
func TestANewContainerDeclinesTheOverlap(t *testing.T) {
	overlapPoll = time.Millisecond
	t.Cleanup(func() { overlapPoll = 500 * time.Millisecond; readyWait = 10 * time.Minute })
	const (
		up         = "up --detach --no-deps --no-recreate --pull never --scale api=2 api"
		healthyNew = "new1|/p-new1|running|0|healthy|h2|sha256:img|"
		created    = "new1|/p-new1|created|0||h2|sha256:img|"
		start      = "new1|/p-new1|running|0|starting|h2|sha256:img|"
		declines   = "new1|/p-new1|exited|75||h2|sha256:img|"
		says       = "services.api.update: its new container declined the overlap (exit status 75, update_decline_status), so this start replaces it stop-first"
	)
	decline75 := 75
	signal := spec.Service{UpdateSignal: "SIGUSR2", UpdateDeclineStatus: &decline75}
	f, log, err := overlapRun(t, signal, nil, created, declines)
	if err != nil || !slices.Equal(f.engine(), []string{up, "rm --force new1"}) || !strings.Contains(log, says) {
		t.Errorf("a decline before the signal: %v, ran %q, logged %s", err, f.engine(), log)
	}
	// Its restart policy restarting it: the engine keeps the exit code meanwhile.
	f, log, err = overlapRun(t, signal, nil, created, "new1|/p-new1|restarting|75||h2|sha256:img|")
	if err != nil || !slices.Equal(f.engine(), []string{up, "rm --force new1"}) || !strings.Contains(log, says) {
		t.Errorf("a decline the restart policy restarts: %v, ran %q, logged %s", err, f.engine(), log)
	}
	f, _, err = overlapRun(t, signal, nil, created, "new1|/p-new1|exited|1||h2|sha256:img|")
	if err == nil || !strings.Contains(err.Error(), "exited (exit code 1)") || !slices.Equal(f.engine(), []string{up, "rm --force new1"}) {
		t.Errorf("another exit status: %v, ran %q", err, f.engine())
	}
	f, _, err = overlapRun(t, signal, nil, start, declines)
	if err == nil || !strings.Contains(err.Error(), "which was sent SIGUSR2 (update_signal)") || !strings.Contains(err.Error(), "exited (exit code 75)") ||
		!slices.Equal(f.engine(), []string{up, "kill --signal SIGUSR2 old1", "rm --force new1"}) {
		t.Errorf("a decline after the signal: %v, ran %q", err, f.engine())
	}
	// Without update_signal, the same loop judges it: Compose's --wait is never asked.
	plain := spec.Service{UpdateDeclineStatus: &decline75}
	f, log, err = overlapRun(t, plain, nil, created, declines)
	if err != nil || !slices.Equal(f.engine(), []string{up, "rm --force new1"}) || !strings.Contains(log, says) {
		t.Errorf("a decline without update_signal: %v, ran %q, logged %s", err, f.engine(), log)
	}
	f, log, err = overlapRun(t, plain, nil, created, "new1|/p-new1|restarting|75||h2|sha256:img|")
	if err != nil || !slices.Equal(f.engine(), []string{up, "rm --force new1"}) || !strings.Contains(log, says) {
		t.Errorf("a decline its restart policy restarts, without update_signal: %v, ran %q, logged %s", err, f.engine(), log)
	}
	f, _, err = overlapRun(t, plain, nil, created, "new1|/p-new1|exited|1||h2|sha256:img|")
	if err == nil || !strings.Contains(err.Error(), "did not become healthy beside the old one, which serves on: its new container /p-new1 is exited (exit code 1)") ||
		!slices.Equal(f.engine(), []string{up, "rm --force new1"}) {
		t.Errorf("another status without update_signal: %v, ran %q", err, f.engine())
	}
	// Restarting after the signal, or with another status, is read on: a restart that comes up
	// serves; one that keeps restarting past readyWait fails.
	f, _, err = overlapRun(t, signal, nil, start, "new1|/p-new1|restarting|1||h2|sha256:img|", healthyNew)
	if err != nil || !slices.Equal(f.engine(), []string{up, "kill --signal SIGUSR2 old1", "stop old1", "rm old1"}) {
		t.Errorf("a restart after the signal: %v, ran %q", err, f.engine())
	}
	readyWait = 0
	_, _, err = overlapRun(t, plain, nil, "new1|/p-new1|restarting|1||h2|sha256:img|")
	readyWait = 10 * time.Minute
	if err == nil || !strings.Contains(err.Error(), "its new container /p-new1 keeps restarting (exit code 1) after 0s") {
		t.Errorf("one that keeps restarting: %v", err)
	}
}

// The engine renders an inspect template over the container's JSON, failing on a key it lacks: a
// container without a healthcheck has no State.Health, and reads as one with no health.
func TestTheContainerFormatReadsAContainerWithoutAHealthcheck(t *testing.T) {
	t.Parallel()
	tpl := template.Must(template.New("").Option("missingkey=error").Parse(containerFormat))
	c := func(state map[string]any) map[string]any {
		return map[string]any{"Id": "c1", "Name": "/p-api-1", "State": state, "Image": "sha256:img",
			"Config": map[string]any{"Labels": map[string]any{hashLabel: "h1"}},
			"Mounts": []any{map[string]any{"Type": "volume", "Name": "p_data"}, map[string]any{"Type": "bind", "Name": ""}}}
	}
	for _, tc := range []struct {
		state map[string]any
		want  string
	}{
		{map[string]any{"Status": "running", "ExitCode": 0}, "c1|/p-api-1|running|0||h1|sha256:img|p_data,"},
		{map[string]any{"Status": "running", "ExitCode": 0, "Health": nil}, "c1|/p-api-1|running|0||h1|sha256:img|p_data,"},
		{map[string]any{"Status": "running", "ExitCode": 0, "Health": map[string]any{"Status": "healthy"}}, "c1|/p-api-1|running|0|healthy|h1|sha256:img|p_data,"},
	} {
		var b bytes.Buffer
		if err := tpl.Execute(&b, c(tc.state)); err != nil {
			t.Fatalf("%v: %v", tc.state, err)
		}
		if b.String() != tc.want {
			t.Errorf("%v: %q, want %q", tc.state, b.String(), tc.want)
		}
	}
}

// A start-first service's update_socket is a volume of its own mounted at the directory, which
// both containers of an overlap mount.
func TestTheUpdateSocketIsAVolume(t *testing.T) {
	t.Parallel()
	var m composeModel
	if err := json.Unmarshal([]byte(`{"name": "p", "services": {"api": {}, "ui": {}}}`), &m); err != nil {
		t.Fatal(err)
	}
	raw, err := contentCompose(&m, nil, []byte("key"), tune.Container{}, hostPlan{Sockets: map[string]string{"api": "/run/handoff"}}, hostNet{})
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]struct {
			Volumes []string `yaml:"volumes"`
		} `yaml:"services"`
		Volumes map[string]any `yaml:"volumes"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if v := doc.Services["api"].Volumes; !slices.Equal(v, []string{"stowage-update-api:/run/handoff"}) || len(doc.Services["ui"].Volumes) != 0 {
		t.Errorf("volumes %v:\n%s", v, raw)
	}
	// Named as the overlap looks for it in the old container: one name, never Compose's default.
	if v, _ := doc.Volumes["stowage-update-api"].(map[string]any); v["name"] != updateVolumeName("p", "api") || updateVolumeName("p", "api") != "p_stowage-update-api" || len(doc.Volumes) != 1 {
		t.Errorf("top-level volumes %v", doc.Volumes)
	}
}

// The networks' record: none, an unreadable one, or another start's replaces a changed start-first
// service stop-first; the start's own overlaps it, laid out otherwise too; takeNetworks removes it
// as the start begins, so only a start that comes up leaves one, and one it cannot remove fails
// the start.
func TestTheNetworksRecord(t *testing.T) {
	t.Parallel()
	r := testRelease(t, "1.0.0")
	r.Spec.Services = map[string]spec.Service{"api": {Update: spec.UpdateStartFirst}}
	dir := t.TempDir()
	record := filepath.Join(dir, NetworksFile)
	start := func(cfg string) (*fakeDocker, string, error) {
		e := &engineState{containers: map[string][]string{"api": {"old1|/p-old1|running|0||h1|sha256:img|"}}, hash: map[string]string{"api": "h2"}}
		var log bytes.Buffer
		f := e.docker(cfg)
		in := &Installer{R: r, O: Options{Dir: dir, Docker: f, Log: &log}}
		if err := in.takeNetworks(); err != nil {
			return f, log.String(), err
		}
		if _, err := os.Stat(record); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("takeNetworks left the record: %v", err)
		}
		if err := in.startFirst(context.Background(), []string{"COMPOSE_PROJECT_NAME=p"}, modelOf(t, `{"services": {"api": {"image": "reg/api:2"}}}`, cfg), nil); err != nil {
			in.keepNetworks()
			return f, log.String(), err
		}
		return f, log.String(), in.recordNetworks()
	}
	const cfg = `{"services": {"api": {}}, "networks": {"default": {"driver": "bridge", "internal": true}}}`
	for _, c := range []struct {
		name, seed, why string
		dir             bool
	}{
		{"none", "", "no start that came up recorded the stack's networks", false},
		{"another start's", `{"default": "other"}` + "\n", "this start makes or changes the network default, which it or a service it depends on joins", false},
		{"one without it", "{}\n", "this start makes or changes the network default, which it or a service it depends on joins", false},
		{"an earlier Stowage's, one digest", strings.Repeat("12", 32) + "\n", "the record of the stack's networks is not in this release's form", false},
		{"unreadable", "", "the record of the stack's networks cannot be read", true},
	} {
		if c.seed != "" {
			if err := os.WriteFile(record, []byte(c.seed), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if c.dir {
			if err := os.Mkdir(record, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if f, log, err := start(cfg); err != nil || len(f.engine()) != 0 || !strings.Contains(log, c.why) || !strings.Contains(log, "so this start replaces it stop-first") {
			t.Fatalf("%s: %v, ran %q, logged %s", c.name, err, f.engine(), log)
		}
		if err := os.Remove(record); err != nil { // the start came up: its own record
			t.Fatal(err)
		}
	}
	// Its own record, written by a start that came up, laid out otherwise: the overlap runs.
	if _, _, err := start(cfg); err != nil {
		t.Fatal(err)
	}
	if f, _, err := start(`{"networks":{"default":{"internal":true,"driver":"bridge"}},"services":{"api":{}}}`); err != nil || !slices.Equal(f.engine(), []string{"up --detach --no-deps --no-recreate --pull never --scale api=2 api", "stop old1", "rm old1"}) {
		t.Fatalf("its own record: %v, ran %q", err, f.engine())
	}
	// A record it cannot remove fails the start, naming it.
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(record, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := start(cfg); err == nil || !strings.Contains(err.Error(), record+", the record of the stack's networks, cannot be removed") {
		t.Fatalf("a record it cannot remove: %v", err)
	}
}

// up records the networks once the stack came up, and not when it did not, a start
// without a start-first service too.
func TestUpRecordsTheNetworksOnceUp(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.r.Spec.Services = map[string]spec.Service{"web": {Update: spec.UpdateStartFirst}}
	e.docker.model = `{"name": "notes", "services": {"web": {"image": "reg/web:1"}}, "networks": {"default": {}}}`
	e.docker.upErr = errors.New("unhealthy")
	if err := e.install(nil); err == nil {
		t.Fatal("the start came up")
	}
	record := filepath.Join(e.dir, NetworksFile)
	if _, err := os.Stat(record); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a start that failed recorded the networks: %v", err)
	}
	e.docker.upErr = nil
	if err := e.install(nil); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(`{"name":"notes_default"}`)) // its definition as Compose runs it
	kept := `{"default":"` + hex.EncodeToString(sum[:]) + `"}` + "\n"
	if b, err := os.ReadFile(record); err != nil || string(b) != kept {
		t.Fatalf("record %q %v", b, err)
	}
	// Through up: the record read as the start begins lets the overlap run; an overlap that fails
	// keeps it, as no network changed.
	overlapped := func(upErr error) (bool, error) {
		st := &engineState{containers: map[string][]string{"web": {"old1|/p-old1|running|0||h1|sha256:img|"}}, hash: map[string]string{"web": "h2"}, upErr: upErr}
		e.docker.answer = st.docker(e.docker.model).answer
		defer func() { e.docker.answer = nil }()
		n := len(e.docker.calls)
		err := e.install(nil)
		for _, c := range e.docker.calls[n:] {
			if strings.Contains(strings.Join(c.Args, " "), " --scale web=2 web") {
				return true, err
			}
		}
		return false, err
	}
	if ran, err := overlapped(errors.New("unhealthy")); !ran || err == nil {
		t.Fatalf("an overlap that fails: ran %v, %v", ran, err)
	}
	if b, err := os.ReadFile(record); err != nil || string(b) != kept {
		t.Fatalf("an overlap that failed dropped the record: %q %v", b, err)
	}
	if ran, err := overlapped(nil); !ran || err != nil {
		t.Fatalf("an overlap through up: ran %v, %v\n%s", ran, err, e.log)
	}
	// A start that fails before it moves a network (here reading the stack's model) puts it back.
	e.docker.answer = func(a string) ([]byte, bool, error) {
		return nil, strings.HasSuffix(a, " config --format json"), errors.New("compose refuses the file")
	}
	if err := e.install(nil); err == nil {
		t.Fatal("the start came up without its model")
	}
	e.docker.answer = nil
	if b, err := os.ReadFile(record); err != nil || string(b) != kept {
		t.Fatalf("an early failure dropped the record: %q %v", b, err)
	}
	// A start whose stack does not come up leaves none: takeNetworks removed it.
	e.docker.upErr = errors.New("unhealthy")
	if err := e.install(nil); err == nil {
		t.Fatal("the start came up")
	}
	if _, err := os.Stat(record); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a start that failed left the record: %v", err)
	}
	e.docker.upErr = nil
	if err := e.install(nil); err != nil {
		t.Fatal(err)
	}
	e.r.Spec.Services = nil
	if err := e.install(nil); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(record); err != nil || string(b) != kept {
		t.Fatalf("a start without a start-first service: record %q %v", b, err)
	}
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(record, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := e.install(nil); err == nil || !strings.Contains(err.Error(), record+", the record of the stack's networks, cannot be removed (directory not empty)") {
		t.Fatalf("a start without a start-first service and a record it cannot remove: %v", err)
	}
}

// One listing of the stack's networks judges their IPv6 and their MTU: either stops the stack once,
// and marks the start as having moved them (a failure after it leaves no record), a teardown that
// fails too; a network the stack does not make, or an MTU that does not read, is no reason to.
func TestTheStacksNetworksAreJudgedOnce(t *testing.T) {
	t.Parallel()
	const all = "n1|p_default|default|\nn2|p_outside|outside|\nn3|p_back|back|true\n"
	for _, c := range []struct {
		name, listed, options string
		ipv6                  bool
		mtu                   int
		calls                 []string // the first words of each, in order
		log                   string
		down                  error
	}{
		{"none made", "", "", true, 1450, []string{"network ls"}, "", nil},
		{"both hold", all, "default 1450\nback 1450\n", false, 1450, []string{"network ls", "network inspect"}, "", nil},
		{"no option is 1500", all, "default \nback 1500\n", false, 1500, []string{"network ls", "network inspect"}, "", nil},
		{"another MTU", all, "default 1450\nback 1500\n", false, 1450, []string{"network ls", "network inspect", "down"}, "the host's MTU is 1450, network back was made with 1500: the stack stops, and its networks are made again", nil},
		{"IPv6 on", all, "default 1450\n", true, 1450, []string{"network ls", "network inspect", "down"}, "IPv6 turned on: the stack stops, and its network is made again", nil},
		{"IPv6 on and another MTU", all, "default 9000\n", true, 1450, []string{"network ls", "network inspect", "down"}, "IPv6 turned on", nil},
		{"IPv6 off", "n1|p_default|default|true\n", "", false, 0, []string{"network ls", "down"}, "IPv6 turned off", nil},
		{"an MTU that does not read", all, "default 9000\n", false, 0, []string{"network ls"}, "", nil},
		{"renamed since, the old one stays", "n1|p_old|default|true\nn3|p_was|back|\n", "", false, 1450, []string{"network ls"}, "", nil},
		{"another network alone", "n2|p_outside|outside|\nn3|p_gone|gone|\n", "", true, 1450, []string{"network ls"}, "", nil},
		{"a teardown that fails", all, "default 9000\nback 1450\n", false, 1450, []string{"network ls", "network inspect", "down"}, "", errors.New("down refused")},
		{"an IPv6 teardown that fails", all, "", true, 0, []string{"network ls", "down"}, "", errors.New("down refused")},
	} {
		var calls []string
		f := &fakeDocker{answer: func(a string) ([]byte, bool, error) {
			switch {
			case strings.HasPrefix(a, "network ls --filter label=com.docker.compose.project=p --format "):
				calls = append(calls, "network ls")
				return []byte(c.listed), true, nil
			case strings.HasPrefix(a, "network inspect "):
				calls = append(calls, "network inspect")
				if strings.Contains(a, " n2") {
					t.Errorf("%s: a network the stack does not make is inspected", c.name)
				}
				return []byte(c.options), true, nil
			case strings.HasSuffix(a, " down --remove-orphans"):
				calls = append(calls, "down")
				return nil, true, c.down
			}
			return nil, false, nil
		}}
		var log bytes.Buffer
		in := &Installer{R: testRelease(t, "1.0.0"), O: Options{Dir: t.TempDir(), Docker: f, Log: &log}}
		m := &composeModel{Networks: map[string]composeNetwork{"default": {Name: "p_default"}, "back": {Name: "p_back"}, "outside": {Name: "p_outside", External: true}}}
		err := in.remakeNetworks(context.Background(), []string{"COMPOSE_PROJECT_NAME=p"}, m, c.ipv6, c.mtu)
		if !errors.Is(err, c.down) || !slices.Equal(calls, c.calls) || in.networksMoved != slices.Contains(c.calls, "down") || !strings.Contains(log.String(), c.log) || c.log == "" && c.down == nil && log.Len() > 0 {
			t.Errorf("%s: %v, ran %q, moved %v, logged %s", c.name, err, calls, in.networksMoved, &log)
		}
	}
}

// joiner names a service whose configuration joins a start-first service's namespaces or mounts
// its volumes, and no other: a Docker keyword equal to its name is none.
func TestJoinerMatchesItsOwnServiceAlone(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		services map[string]runService
		service  string
		want     string
	}{
		{map[string]runService{"api": {}, "side": {Ipc: "service:api"}}, "api", "side"},
		{map[string]runService{"api": {}, "side": {Pid: "service:api"}}, "api", "side"},
		{map[string]runService{"api": {}, "side": {VolumesFrom: []string{"service:api:rw"}}}, "api", "side"},
		{map[string]runService{"api": {}, "side": {VolumesFrom: []string{"api"}}}, "api", "side"},
		{map[string]runService{"api": {}, "side": {VolumesFrom: []string{"api:ro"}}}, "api", "side"},
		{map[string]runService{"api": {}, "side": {VolumesFrom: []string{"api-worker"}}}, "api", ""},
		{map[string]runService{"api": {}, "side": {Links: []string{"api:www"}}}, "api", "side"},
		{map[string]runService{"api": {}, "side": {Links: []string{"api-worker"}}}, "api", ""},
		{map[string]runService{"api": {}, "side": {ExternalLinks: []string{"p-api-1:api"}}}, "api", "side"},
		{map[string]runService{"api": {}, "side": {ExternalLinks: []string{"p-db-1"}}}, "api", ""},
		{map[string]runService{"api": {}, "side": {ExternalLinks: []string{"p_api_1"}}}, "api", "side"},
		{map[string]runService{"api": {}, "side": {ExternalLinks: []string{"/p-api-1:api"}}}, "api", "side"},
		{map[string]runService{"host": {}, "lan": {NetworkMode: "host", Pid: "host"}}, "host", ""},
		{map[string]runService{"api": {}, "side": {NetworkMode: "container:p-api-1"}}, "api", "side"},
		{map[string]runService{"api": {}, "side": {VolumesFrom: []string{"container:p-api-2:ro"}}}, "api", "side"},
		{map[string]runService{"api": {}, "side": {NetworkMode: "container:p-api-worker-1"}}, "api", ""},
		{map[string]runService{"api": {}, "side": {NetworkMode: "container:q-api-1"}}, "api", ""},
	} {
		if got := joiner(c.services, c.service, "p"); got != c.want {
			t.Errorf("%+v: joiner %q, want %q", c.services, got, c.want)
		}
	}
	if got := joiner(map[string]runService{"api": {}, "side": {NetworkMode: "container:-api-1"}}, "api", ""); got != "" {
		t.Errorf("without a project: joiner %q", got)
	}
}

// The engine tells a container that joins the old one by its ID or name, or mounts its volumes,
// from one in no namespace of its: the first replaces the service stop-first.
func TestAContainerJoiningTheOldOneIsTheEngines(t *testing.T) {
	t.Parallel()
	old := container{ID: "old1", Name: "/p-api-1"}
	for _, c := range []struct {
		joins []string
		want  string
	}{
		{[]string{"old1|/p-api-1|bridge||||", "s1|/side|container:old1||||"}, "side"},
		{[]string{"s1|/outside|bridge|container:p-api-1|||"}, "outside"},
		{[]string{"s1|/side|bridge||container:old1||"}, "side"},
		{[]string{"s1|/side|bridge|||p-api-1:ro,|"}, "side"},
		{[]string{"s1|/side|bridge|||old1,|"}, "side"},
		{[]string{"s1|/side|container:other|host|private|p-db-1,|"}, ""},
		{[]string{"s1|/side|container:old||||"}, "side"},                                   // a short ID
		{[]string{"old1|/p-api-1|container:old1||||"}, ""},                                 // itself
		{[]string{"gone|/gone|container:old1||||", "s1|/side|container:old1||||"}, "side"}, // one removed meanwhile
		{[]string{"s1|/side|bridge||||/p-api-1:/side/api,"}, "side"},                       // a link
		{[]string{"s1|/side|bridge||||/p-db-1:/side/db,"}, ""},
		{[]string{"s1|/side|bridge||||p-api-1:www,"}, "side"},
		{[]string{"s1|/side|bridge||||old1:www,"}, "side"},                  // a link by ID
		{[]string{"s1|/side|bridge||||old:www,"}, "side"},                   // a link by a prefix of its ID
		{[]string{"s1|/side|bridge||||old:www,", "s2|/old|bridge||||"}, ""}, // a link to a container named old
		{[]string{"s1|/side|container:old||||", "s2|/old|bridge||||"}, ""},  // a container named old
		{nil, ""},
	} {
		e := &engineState{joins: c.joins}
		in := &Installer{R: testRelease(t, "1.0.0"), O: Options{Dir: t.TempDir(), Docker: e.docker("{}")}}
		if got, err := (&engineRead{in: in, m: &composeModel{Name: "p"}}).joinedContainer(context.Background(), old); err != nil || got != c.want {
			t.Errorf("%q: %q %v, want %q", c.joins, got, err, c.want)
		}
	}
	// One the engine cannot read for another reason fails the start, as does a line that does not
	// read: the check is never skipped.
	busy := &engineState{joins: []string{"gone|/g|||||", "busy|/b||||||", "s1|/side|bridge||||"}}
	in0 := &Installer{R: testRelease(t, "1.0.0"), O: Options{Dir: t.TempDir(), Docker: busy.docker("{}")}}
	if _, err := (&engineRead{in: in0, m: &composeModel{Name: "p"}}).joinedContainer(context.Background(), old); err == nil || !strings.Contains(err.Error(), "reading the engine's containers: Cannot connect to the Docker daemon") {
		t.Errorf("an engine error: %v", err)
	}
	e := &engineState{joins: []string{"s1|/side"}}
	in := &Installer{R: testRelease(t, "1.0.0"), O: Options{Dir: t.TempDir(), Docker: e.docker("{}")}}
	if _, err := (&engineRead{in: in, m: &composeModel{Name: "p"}}).joinedContainer(context.Background(), old); err == nil || !strings.Contains(err.Error(), "reading the engine's containers") {
		t.Errorf("a container that does not read: %v", err)
	}
}

// A failed new container's last lines: each indented, at most successorBytes, cut at a line where
// one fits (else within the last), invalid bytes and control characters shown as ?, a carriage
// return dropped; blank output, or a read that fails (its stderr is docker's), is nothing. The
// engine's CLI gives them on its Stream.
func TestTheLastLinesOfAFailedContainer(t *testing.T) {
	t.Parallel()
	read := func(out string, err error) string {
		in := &Installer{O: Options{Docker: streamTool{out: out, err: err}}}
		return in.lastLines(context.Background(), "c1", nil)
	}
	if got := read("a\r\n\xffb\x1b[2J\tc\n", nil); got != "  | a\n  | ?b?[2J\tc" {
		t.Errorf("%q", got)
	}
	if got := read(strings.Repeat("x", successorBytes)+"\nlast\n", nil); got != "  | last" {
		t.Errorf("cut: %q", got)
	}
	if got := read("first\n"+strings.Repeat("y", successorBytes+10)+"\n", nil); got != "  | "+strings.Repeat("y", successorBytes) {
		t.Errorf("a last line over the bound: %q", got)
	}
	if got := read(strings.Repeat("z", 9)+"\n"+strings.Repeat("w", successorBytes), nil); got != "  | "+strings.Repeat("w", successorBytes) {
		t.Errorf("a window starting at a line: %q", got)
	}
	if got := read(strings.Repeat("é", successorBytes), nil); !strings.HasPrefix(got, "  | é") {
		t.Errorf("a cut within a character: %q", got[:8])
	}
	if got := read("ok\u202eko\u2028x", nil); got != "  | ok?ko?x" {
		t.Errorf("format characters: %q", got)
	}
	if got := read(" \n", nil); got != "" {
		t.Errorf("blank: %q", got)
	}
	if got := read("Error response from daemon: No such container: c1\n", errors.New("exit status 1")); got != "" {
		t.Errorf("a read that fails: %q", got)
	}
}

// streamTool writes out on a command's Stream, as the engine's CLI does, and fails with err.
type streamTool struct {
	out string
	err error
}

func (s streamTool) Run(_ context.Context, c Cmd) ([]byte, error) {
	if c.Stream != nil {
		_, _ = io.WriteString(c.Stream, s.out)
	}
	return nil, s.err
}

// runTool is a Tool answering each run with run.
type runTool func(c Cmd) ([]byte, error)

func (f runTool) Run(_ context.Context, c Cmd) ([]byte, error) { return f(c) }

// The ready file's read is bounded, and only a regular file is one: a directory or a link is
// refused naming what it is.
func TestTheReadyFilesReadIsBounded(t *testing.T) {
	t.Parallel()
	entry := func(h tar.Header, content []byte) []byte {
		var b bytes.Buffer
		w := tar.NewWriter(&b)
		h.Size = int64(len(content))
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(content)
		_ = w.Close()
		return b.Bytes()
	}
	read := func(archive []byte, stream bool) error {
		in := &Installer{O: Options{Docker: runTool(func(c Cmd) ([]byte, error) {
			if !stream {
				return archive, nil
			}
			if _, err := c.Stdout.Write(archive); err != nil {
				return nil, errors.Join(errors.New("docker cp"), err) // as a command whose output stops
			}
			return nil, nil
		})}}
		_, _, err := in.readyFile(context.Background(), "new1", "/run/hand/ready")
		return err
	}
	at := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for _, stream := range []bool{true, false} {
		if err := read(entry(tar.Header{Name: "hand/ready", Typeflag: tar.TypeReg, ModTime: at}, make([]byte, maxReadyFile)), stream); err != nil {
			t.Errorf("a file at the bound: %v", err)
		}
		if err := read(entry(tar.Header{Name: "hand/ready", Typeflag: tar.TypeReg, ModTime: at}, make([]byte, maxReadyFile+100<<10)), stream); err == nil || !strings.Contains(err.Error(), "update_ready /run/hand/ready, with what /run/hand holds beside it, is over 1048576 bytes in the container") {
			t.Errorf("a file over it: %v", err)
		}
	}
	if err := read(entry(tar.Header{Name: "hand/ready", Typeflag: tar.TypeDir, ModTime: at}, nil), true); err == nil || !strings.Contains(err.Error(), "update_ready /run/hand/ready is a directory in the container: it must be a regular file the new container writes") {
		t.Errorf("a directory: %v", err)
	}
	if err := read(entry(tar.Header{Name: "hand/ready", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd", ModTime: at}, nil), true); err == nil || !strings.Contains(err.Error(), "is a symbolic link") {
		t.Errorf("a link: %v", err)
	}
	if err := read(entry(tar.Header{Name: "hand/ready", Typeflag: tar.TypeReg, ModTime: at}, make([]byte, maxReadyFile+1)), true); err == nil || !strings.Contains(err.Error(), "update_ready /run/hand/ready is over 1048576 bytes in the container: it must be a small file") {
		t.Errorf("a file one byte over: %v", err)
	}
	// The directory's archive tells the file's absence; a failed copy is an error whatever the
	// engine's wording, which differs between engines.
	stamp := func(archive []byte, err error) (bool, error) {
		in := &Installer{O: Options{Docker: runTool(func(c Cmd) ([]byte, error) {
			if a := strings.Join(c.Args, " "); a != "cp new1:/run/hand -" {
				t.Errorf("ran %q", a)
			}
			return archive, err
		})}}
		_, there, err := in.readyFile(context.Background(), "new1", "/run/hand/ready")
		return there, err
	}
	if there, err := stamp(tarOfContent(t, "", at, ""), nil); there || err != nil {
		t.Errorf("a directory without it: %v %v", there, err)
	}
	if there, err := stamp(entry(tar.Header{Name: "./hand/ready", Typeflag: tar.TypeReg, ModTime: at}, []byte("1")), nil); !there || err != nil {
		t.Errorf("an entry named ./hand/ready: %v %v", there, err)
	}
	if there, err := stamp(entry(tar.Header{Name: "other/ready", Typeflag: tar.TypeReg, ModTime: at}, []byte("1")), nil); there || err != nil {
		t.Errorf("another directory's file: %v %v", there, err)
	}
	for _, wording := range []string{"Error response from daemon: Could not find the file /run/hand in container new1", "Error: No such container:path: new1:/run/hand", "Error: copying from container: stat /run/hand: no such file or directory"} {
		if there, err := stamp(nil, errors.New(wording)); there || err == nil || err.Error() != wording {
			t.Errorf("%s: %v %v", wording, there, err)
		}
	}
}
