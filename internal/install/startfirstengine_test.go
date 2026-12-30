package install

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/norvexlabs/stowage/internal/spec"
)

// stackEngine is an engine running project p: its containers by ID, as inspect renders them
// (containerFormat and joinsFormat), each service's. An `up` of an overlap adds the service's new
// container, healthy; stop and rm take one away. reads are the reads made of it, by kind.
type stackEngine struct {
	cfg     string              // `compose config --format json`
	hash    map[string]string   // each service's configuration, as this start runs it
	ids     map[string][]string // each service's containers; "" another project's
	rows    map[string]string   // by ID: name|state|exit|health|hash|image|volumes
	joins   map[string]string   // by ID: network|pid|ipc|volumes_from|links
	removed []string            // listed, then gone
	noImage string              // an image the engine does not hold
	onUp    func(service string)
	reads   []string
	ran     []string
}

func (e *stackEngine) Run(_ context.Context, c Cmd) ([]byte, error) {
	a := strings.Join(c.Args, " ")
	last := c.Args[len(c.Args)-1]
	read := func(kind string) { e.reads = append(e.reads, kind) }
	lines := func(l []string) []byte { return []byte(strings.Join(l, "\n") + "\n") }
	switch {
	case strings.HasSuffix(a, " config --format json"):
		read("config")
		return []byte(e.cfg), nil
	case strings.Contains(a, " config --hash "):
		read("hash")
		var out []string
		for _, name := range slices.Sorted(maps.Keys(e.hash)) {
			if last == "*" || last == name {
				out = append(out, name+" "+e.hash[name])
			}
		}
		return lines(out), nil
	case strings.HasPrefix(a, "image inspect --format {{.Id}} "):
		read("image")
		if e.noImage != "" && slices.Contains(c.Args[4:], e.noImage) {
			return nil, errors.New("Error: No such image: " + e.noImage)
		}
		return []byte(strings.Repeat("sha256:img\n", len(c.Args)-4)), nil
	case strings.HasPrefix(a, "compose ") && strings.Contains(a, " ps --all --quiet "):
		read("ps " + last)
		return lines(e.ids[last]), nil
	case strings.HasPrefix(a, "ps --all "):
		read("ps")
		var out []string
		for _, name := range slices.Sorted(maps.Keys(e.ids)) {
			for _, id := range e.ids[name] {
				if slices.Contains(c.Args, "--format") {
					id += "|" + name
				}
				out = append(out, id)
			}
		}
		return lines(out), nil
	case strings.HasPrefix(a, "inspect --type container --format "):
		kind := "inspect"
		if strings.Contains(a, "HostConfig.NetworkMode") {
			kind = "joins"
		}
		read(kind)
		var out, failed []string
		for _, id := range c.Args[5:] {
			name, row, _ := strings.Cut(e.rows[id], "|")
			switch {
			case slices.Contains(e.removed, id):
				failed = append(failed, "Error: No such container: "+id)
			case kind == "joins":
				j := e.joins[id]
				if j == "" {
					j = "p_default||||"
				}
				out = append(out, id+"|"+name+"|"+j)
			default:
				out = append(out, id+"|"+name+"|"+row)
			}
		}
		if len(failed) > 0 {
			return lines(out), errors.New(strings.Join(failed, "\n"))
		}
		return lines(out), nil
	case strings.Contains(a, " up --detach --no-deps "):
		id := "new-" + last
		e.ids[last] = append(e.ids[last], id)
		e.rows[id] = "/p-" + last + "-2|running|0|healthy|" + e.hash[last] + "|sha256:img|"
		e.ran = append(e.ran, "up "+last)
		if e.onUp != nil {
			e.onUp(last)
		}
		return nil, nil
	case strings.HasPrefix(a, "stop "):
		e.ran = append(e.ran, a)
		return nil, nil
	case strings.HasPrefix(a, "rm "):
		e.ran = append(e.ran, a)
		for s := range e.ids {
			e.ids[s] = slices.DeleteFunc(e.ids[s], func(id string) bool { return id == last })
		}
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected: docker %s", a)
}

// threeOnDB is an engine running api, bot and web, start-first, each depending on db, whose
// configurations changed when changed.
func threeOnDB(changed bool) *stackEngine {
	e := &stackEngine{hash: map[string]string{"db": "d1"}, ids: map[string][]string{"db": {"id-db"}, "": {"id-else"}},
		rows: map[string]string{"id-db": "/p-db-1|running|0|healthy|d1|sha256:img|", "id-else": "/else|running|0|||sha256:other|"}, joins: map[string]string{},
		cfg: `{"name": "p", "services": {"db": {"image": "reg/db:1", "networks": {"default": null}},
			"api": {"image": "reg/api:1", "depends_on": {"db": {}}, "networks": {"default": null}},
			"bot": {"image": "reg/bot:1", "depends_on": {"db": {}}, "networks": {"default": null}},
			"web": {"image": "reg/web:1", "depends_on": {"db": {}}, "networks": {"default": null}}}, "networks": {"default": {"name": "p_default"}}}`}
	for _, s := range []string{"api", "bot", "web"} {
		e.hash[s], e.ids[s], e.rows["id-"+s] = "h1", []string{"id-" + s}, "/p-"+s+"-1|running|0|healthy|h1|sha256:img|"
		if changed {
			e.hash[s] = "h2"
		}
	}
	return e
}

// startThree runs startFirst of e's stack after a start that came up on the same networks, and
// gives its log; e's reads and ran are that second start's alone.
func startThree(t *testing.T, e *stackEngine) (string, error) {
	t.Helper()
	r := testRelease(t, "1.0.0")
	sf := spec.Service{Update: spec.UpdateStartFirst}
	r.Spec.Services = map[string]spec.Service{"api": sf, "bot": sf, "web": sf}
	var m composeModel
	if err := json.Unmarshal([]byte(e.cfg), &m); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	in := &Installer{R: r, O: Options{Dir: t.TempDir(), Docker: e, Log: &log}}
	first := *e
	first.ids, first.rows, first.removed, first.noImage = map[string][]string{}, map[string]string{}, nil, ""
	in.O.Docker = &first
	if err := in.startFirst(context.Background(), []string{"COMPOSE_PROJECT_NAME=p"}, &m, nil); err != nil {
		t.Fatal(err)
	}
	if err := in.recordNetworks(); err != nil {
		t.Fatal(err)
	}
	if err := in.takeNetworks(); err != nil {
		t.Fatal(err)
	}
	in.O.Docker = e
	err := in.startFirst(context.Background(), []string{"COMPOSE_PROJECT_NAME=p"}, &m, nil)
	return log.String(), err
}

// A start reads the engine once for all its start-first services: one digest of every service, one
// inspection of their images, one listing of the engine and one inspection of the stack's
// containers, whatever their number; an overlap adds a snapshot of its own, taken after the one
// before it.
func TestAStartReadsTheEngineOnce(t *testing.T) {
	t.Parallel()
	e := threeOnDB(false)
	if log, err := startThree(t, e); err != nil || !slices.Equal(e.reads, []string{"hash", "image", "ps", "inspect"}) || len(e.ran) > 0 || log != "" {
		t.Errorf("nothing changed: %v, read %q, ran %q, logged %s", err, e.reads, e.ran, log)
	}
	e = threeOnDB(true)
	log, err := startThree(t, e)
	want := []string{"hash", "image"}
	var ran []string
	for _, s := range []string{"api", "bot", "web"} {
		want = append(want, "ps", "inspect", "joins", "ps "+s, "inspect") // the last two, of its new container
		ran = append(ran, "up "+s, "stop id-"+s, "rm id-"+s)
	}
	if err != nil || !slices.Equal(e.reads, want) || !slices.Equal(e.ran, ran) {
		t.Errorf("all changed: %v, read %q, ran %q, logged %s", err, e.reads, e.ran, log)
	}
	// One that cannot overlap costs no other snapshot.
	e = threeOnDB(true)
	e.rows["id-db"] = "/p-db-1|running|0|unhealthy|d1|sha256:img|"
	if log, err := startThree(t, e); err != nil || !slices.Equal(e.reads, []string{"hash", "image", "ps", "inspect"}) || strings.Count(log, "its dependency db, or finds it not serving, so this start replaces it stop-first") != 3 {
		t.Errorf("none can overlap: %v, read %q, logged %s", err, e.reads, log)
	}
}

// A snapshot taken before an overlap tells nothing of what came while the overlap waited: a
// dependency that stopped serving, or a container that joined the next service's.
func TestAnOverlapEndsTheSnapshot(t *testing.T) {
	t.Parallel()
	e := threeOnDB(true)
	e.onUp = func(string) { e.rows["id-db"] = "/p-db-1|running|0|unhealthy|d1|sha256:img|" }
	log, err := startThree(t, e)
	if err != nil || !slices.Equal(e.ran, []string{"up api", "stop id-api", "rm id-api"}) ||
		!strings.Contains(log, "services.bot.update: this start makes or changes its dependency db, or finds it not serving") {
		t.Errorf("a dependency that fails meanwhile: %v, ran %q, logged %s", err, e.ran, log)
	}
	e = threeOnDB(true)
	e.onUp = func(string) {
		e.ids[""] = []string{"id-else", "id-late"}
		e.rows["id-late"], e.joins["id-late"] = "/late|running|0|||sha256:other|", "container:id-bot||||"
	}
	log, err = startThree(t, e)
	if err != nil || slices.Contains(e.ran, "up bot") || !slices.Contains(e.ran, "up web") || !strings.Contains(log, "services.bot.update: the container late joins its container's namespaces") {
		t.Errorf("a container that joins meanwhile: %v, ran %q, logged %s", err, e.ran, log)
	}
}

// Containers removed since the listing are left out by one more inspection, not one each; a
// service whose container is one of them has none, which the stack's start makes.
func TestContainersGoneSinceTheListing(t *testing.T) {
	t.Parallel()
	e := threeOnDB(true)
	e.ids[""] = []string{"id-else", "id-x", "id-y", "id-z"}
	e.removed = []string{"id-x", "id-z", "id-api"}
	e.rows["id-y"] = "/y|running|0|||sha256:other|"
	log, err := startThree(t, e)
	if err != nil || !slices.Equal(e.reads[:6], []string{"hash", "image", "ps", "inspect", "inspect", "joins"}) || e.reads[6] != "joins" || slices.Contains(e.ran, "up api") || !slices.Contains(e.ran, "up bot") {
		t.Errorf("%v, read %q, ran %q, logged %s", err, e.reads, e.ran, log)
	}
}

// An image the engine does not hold is an error for a service that has a container alone.
func TestAnImageTheEngineDoesNotHold(t *testing.T) {
	t.Parallel()
	e := threeOnDB(false)
	e.noImage, e.ids["web"] = "reg/web:1", nil
	if log, err := startThree(t, e); err != nil || len(e.ran) > 0 || log != "" {
		t.Errorf("a service without a container: %v, ran %q, logged %s", err, e.ran, log)
	}
	e = threeOnDB(false)
	e.noImage = "reg/web:1"
	if _, err := startThree(t, e); err == nil || !strings.Contains(err.Error(), "services.web: its image reg/web:1: Error: No such image: reg/web:1") {
		t.Errorf("a service with one: %v", err)
	}
	// A digest Compose does not give is no change: the start fails rather than overlap.
	e = threeOnDB(false)
	delete(e.hash, "bot")
	if _, err := startThree(t, e); err == nil || !strings.Contains(err.Error(), "services.bot: its configuration's digest: docker compose config --hash gives none") || len(e.ran) > 0 {
		t.Errorf("no digest: %v, ran %q", err, e.ran)
	}
}

// A start-first service overlaps when a network no service of its depends_on chain joins changed,
// and not when one of its own did, or one of a service it depends on, which Compose makes again
// under that service as the overlap starts.
func TestTheNetworksAnOverlapChecks(t *testing.T) {
	t.Parallel()
	const stack = `{"services": {"api": {"image": "reg/api:2", "networks": {"front": null}, "depends_on": {"db": {}}},
		"db": {"image": "reg/db:1", "networks": {"back": null}, "depends_on": {"init": {}}}, "init": {"image": "reg/init:1", "networks": {"deep": null}},
		"other": {"image": "reg/other:1", "networks": {"apart": null}}}, "networks": {"front": {}, "back": {}, "deep": {}, "apart": {}}}`
	for _, c := range []struct {
		now, content string
		moved        string // the network named, "" when the overlap runs
	}{
		{`{}`, "", ""},
		{`{"networks": {"apart": {"internal": true}}}`, "", ""},
		{`{"networks": {"new": {}}, "services": {"other": {"networks": {"new": null}}}}`, "", ""},
		{`{"networks": {"front": {"internal": true}}}`, "", "front"},
		{`{"networks": {"back": {"internal": true}}}`, "", "back"},
		{`{"networks": {"deep": {"labels": {"a": "b"}}}}`, "", "deep"},
		{`{"services": {"api": {"networks": {"apart": null}}}}`, "", ""}, // one the last start ran, as it ran it
		{`{"networks": {"new": {}}, "services": {"api": {"networks": {"new": null}}}}`, "", "new"},
		{`{"services": {"api": {"networks": {"undefined": null}}}}`, "", "undefined"},
		{`{}`, "networks: {front: {driver_opts: {com.docker.network.driver.mtu: \"1450\"}}}\n", "front"},
		{`{}`, "networks: {apart: {driver_opts: {com.docker.network.driver.mtu: \"1450\"}}}\n", ""},
	} {
		in := &Installer{O: Options{Dir: t.TempDir()}}
		in.cameUpWith(t, modelOf(t, stack, "{}"))
		if c.content != "" {
			if err := os.WriteFile(in.path(ContentCompose), []byte(c.content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		m := modelOf(t, stack, c.now)
		run, err := in.runStack(m)
		if err != nil {
			t.Fatal(err)
		}
		want := ""
		if c.moved != "" {
			want = "this start makes or changes the network " + c.moved + ", which it or a service it depends on joins"
		}
		if got := in.networksMovedFor(m, run, "api"); got != want {
			t.Errorf("%s %s: %q, want %q", c.now, c.content, got, want)
		}
	}
}

// What the installer adds to a service (ContentCompose) counts as the compose file's own: a port
// it publishes, an address it fixes, and the host's network, whose ports are the host's.
func TestTheStackAsTheStartRunsIt(t *testing.T) {
	t.Parallel()
	in := &Installer{O: Options{Dir: t.TempDir()}}
	m := modelOf(t, `{"services": {"api": {"ports": [{"target": 80}], "pid": "service:db"}, "db": {"networks": {"default": {"ipv4_address": "172.30.0.5"}}},
		"echo": {"links": ["db"]}, "own": {}}}`, "{}")
	plain, err := in.runStack(m)
	if err != nil {
		t.Fatal(err)
	}
	if a := plain.services["api"]; a.NetworkMode != "" || len(a.Ports) != 1 || a.Pid != "service:db" || fixedNet(a.Networks) || len(a.Networks) != 1 || !fixedNet(plain.services["db"].Networks) || !slices.Equal(plain.services["echo"].Links, []string{"db"}) {
		t.Errorf("without a content file: %+v", plain.services)
	}
	const content = `services:
  api: {network_mode: host}
  db: {networks: {default: {}}}
  echo: {ports: [{host_ip: 127.0.0.1, target: 9090, published: "9090"}]}
  own: {networks: {default: {}, lan: {ipv4_address: 192.0.2.7}}}
networks:
  lan: {driver: ipvlan}
`
	if err := os.WriteFile(in.path(ContentCompose), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	run, err := in.runStack(m)
	if err != nil {
		t.Fatal(err)
	}
	if a := run.services["api"]; a.NetworkMode != "host" || len(a.Networks) != 0 || len(a.Ports) != 1 {
		t.Errorf("on the host's network: %+v", a)
	}
	if !fixedNet(run.services["db"].Networks) || len(run.services["echo"].Ports) != 1 || !fixedNet(run.services["own"].Networks) || len(run.services["own"].Networks) != 2 {
		t.Errorf("added: %+v", run.services)
	}
	if run.networks["lan"] == "" || run.networks["default"] != plain.networks["default"] {
		t.Errorf("networks %v, before %v", run.networks, plain.networks)
	}
	if err := os.WriteFile(in.path(ContentCompose), []byte("services: ["), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := in.runStack(m); err == nil || !strings.HasPrefix(err.Error(), ContentCompose+": ") {
		t.Errorf("a content file that does not read: %v", err)
	}
}

// A network's record is of what Compose runs, whichever of the compose file and the installer
// (ContentCompose) gives a setting: one that moves between them changes nothing, its value does.
func TestANetworkIsJudgedAsMerged(t *testing.T) {
	t.Parallel()
	// As `docker compose config` renders a network: its name, and an ipam even when none is set.
	compose := func(keys string) string {
		return `{"name": "p", "services": {"api": {"image": "reg/api:2", "networks": {"front": null}}},
			"networks": {"front": {"name": "p_front", "ipam": {}` + keys + `}}}`
	}
	const none = `{"name": "p", "services": {"api": {"image": "reg/api:2", "networks": {"front": null}}}}`
	added := func(def string) string { return "networks: {front: " + def + "}\n" }
	mtu := func(v string) string { return `{driver_opts: {com.docker.network.driver.mtu: ` + v + `}}` }
	const ipvlan = `{driver: ipvlan, driver_opts: {parent: lan, ipvlan_mode: l2}, ipam: {config: [{subnet: 192.0.2.0/24}]}}`
	type stack struct{ compose, content string }
	for _, c := range []struct {
		name string
		a, b stack
		same bool
	}{
		{"an option", stack{compose(""), added(mtu(`"1450"`))}, stack{compose(`, "driver_opts": {"com.docker.network.driver.mtu": "1450"}`), ""}, true},
		{"an option as a number", stack{compose(""), added(mtu("1450"))}, stack{compose(`, "driver_opts": {"com.docker.network.driver.mtu": "1450"}`), ""}, true},
		{"an option's value", stack{compose(""), added(mtu(`"1450"`))}, stack{compose(`, "driver_opts": {"com.docker.network.driver.mtu": "1400"}`), ""}, false},
		{"an option beside another", stack{compose(`, "driver_opts": {"a": "1"}`), added(mtu(`"1450"`))}, stack{compose(`, "driver_opts": {"a": "1", "com.docker.network.driver.mtu": "1450"}`), ""}, true},
		{"the other option gone", stack{compose(`, "driver_opts": {"a": "1"}`), added(mtu(`"1450"`))}, stack{compose(""), added(mtu(`"1450"`))}, false},
		{"the installer's value over the file's", stack{compose(`, "driver_opts": {"com.docker.network.driver.mtu": "9000"}`), added(mtu(`"1450"`))}, stack{compose(""), added(mtu(`"1450"`))}, true},
		{"a label", stack{compose(`, "labels": {"b": "2"}`), added(`{labels: {a: "1"}}`)}, stack{compose(`, "labels": {"a": "1", "b": "2"}`), ""}, true},
		{"a label of a list", stack{compose(""), added(`{labels: [a=1, c]}`)}, stack{compose(`, "labels": {"a": "1", "c": ""}`), ""}, true},
		{"a label's value of a list", stack{compose(""), added(`{labels: [a=2]}`)}, stack{compose(`, "labels": {"a": "1"}`), ""}, false},
		{"IPv6", stack{compose(""), added(`{enable_ipv6: true}`)}, stack{compose(`, "enable_ipv6": true`), ""}, true},
		{"IPv6 off", stack{compose(""), added(`{enable_ipv6: true}`)}, stack{compose(`, "enable_ipv6": false`), ""}, false},
		{"a whole network", stack{none, added(ipvlan)}, stack{compose(`, "driver": "ipvlan", "driver_opts": {"parent": "lan", "ipvlan_mode": "l2"}, "ipam": {"config": [{"subnet": "192.0.2.0/24"}]}`), ""}, true},
		{"a whole network's subnet", stack{none, added(ipvlan)}, stack{compose(`, "driver": "ipvlan", "driver_opts": {"parent": "lan", "ipvlan_mode": "l2"}, "ipam": {"config": [{"subnet": "192.0.3.0/24"}]}`), ""}, false},
		{"a name", stack{compose(""), ""}, stack{strings.Replace(compose(""), "p_front", "other", 1), ""}, false},
		// How Compose merges two ipam is not judged: a change of either half is one.
		{"an ipam of both", stack{compose(`, "ipam": {"driver": "x"}`), added(ipvlan)}, stack{compose(`, "ipam": {"driver": "y"}`), added(ipvlan)}, false},
	} {
		for _, way := range [][2]stack{{c.a, c.b}, {c.b, c.a}} {
			in := &Installer{O: Options{Dir: t.TempDir()}}
			run := func(s stack) (*composeModel, stackRun) {
				if err := os.WriteFile(in.path(ContentCompose), []byte(s.content), 0o644); err != nil {
					t.Fatal(err)
				}
				m := modelOf(t, s.compose, "{}")
				r, err := in.runStack(m)
				if err != nil {
					t.Fatal(err)
				}
				return m, r
			}
			_, before := run(way[0])
			raw, err := json.Marshal(before.networks)
			if err != nil {
				t.Fatal(err)
			}
			in.prevNetworks = string(raw)
			m, now := run(way[1])
			if got := in.networksMovedFor(m, now, "api"); (got == "") != c.same {
				t.Errorf("%s, %+v then %+v: %q, want the overlap %v", c.name, way[0], way[1], got, c.same)
			}
		}
	}
}
