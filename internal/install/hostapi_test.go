package install

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// asCaller is h's app routes as service calls them, given groups (none: every group).
func asCaller(h *Hostd, service string, groups ...string) http.Handler {
	api := h.routes(true)
	c := appCaller{service: service, may: func(g string) bool { return len(groups) == 0 || slices.Contains(groups, g) }}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), appCallerKey{}, c)))
	})
}

// tokenHeld is the token of the one service h's app socket answers, "" for none.
func tokenHeld(h *Hostd) string {
	if c := h.appCallers(); len(c) == 1 {
		return c[0].token
	}
	return ""
}

// withHostAPI sets a release's host_api.
func withHostAPI(a spec.HostAPI) func(*spec.Spec) {
	return func(s *spec.Spec) { s.Shapes.Kairos.HostAPI = a }
}

// askApp is the app socket's answer to a request of e's daemon carrying token.
func askApp(e *env, token, method, path string) (int, string) {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, path, strings.NewReader("{}"))
	r.Header.Set("Authorization", "Bearer "+token)
	daemon(e, &fakeHost{}).AppHandler().ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

// Every route the app socket serves is of one group: a service given that group alone reaches it,
// and one given every other group is refused, told which it lacks.
func TestEachAppRouteIsItsGroupsAlone(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	if err := e.install(vm); err != nil {
		t.Fatal(err)
	}
	routes := map[string][]string{
		spec.HostStatus: {"GET /v1/status", "GET /v1/services", "GET /v1/services/api/logs", "GET /v1/reset-db", "GET /v1/health", "GET /v1/updates",
			"GET /v1/rollback", "GET /v1/job", "GET /v1/events", "GET /v1/network", "GET /v1/uplinks", "GET /v1/lan", "GET /v1/ssh-allow",
			"GET /v1/backup/config", "GET /v1/backup/status", "GET /v1/backup/list"},
		spec.HostSets:      {"POST /v1/nftables/ingest/sets/probes"},
		spec.HostBackup:    {"POST /v1/backup/config", "POST /v1/backup", "POST /v1/backup/verify"},
		spec.HostNetwork:   {"POST /v1/network", "POST /v1/network/confirm", "POST /v1/network/revert", "POST /v1/network/reset", "POST /v1/uplinks"},
		spec.HostLifecycle: {"POST /v1/services/api/restart", "POST /v1/upgrade", "POST /v1/rollback", "POST /v1/reboot", "POST /v1/shutdown"},
	}
	if got := slices.Sorted(maps.Keys(routes)); !slices.Equal(got, slices.Sorted(slices.Values(spec.HostGroups))) {
		t.Fatalf("groups tested: %q", got)
	}
	for group, patterns := range routes {
		others := slices.DeleteFunc(slices.Clone(spec.HostGroups), func(g string) bool { return g == group })
		for _, pattern := range patterns {
			method, path, _ := strings.Cut(pattern, " ")
			h := daemon(e, &fakeHost{})
			var refused errOf
			if code := call(t, asCaller(h, "vpn", others...), method, path, nil, &refused); code != http.StatusForbidden ||
				!strings.HasSuffix(refused.Error, "to a service given the "+group+" routes, which shapes.kairos.host_api does not give vpn") {
				t.Errorf("%s without %s: %d %q", pattern, group, code, refused.Error)
			}
			w := httptest.NewRecorder()
			asCaller(h, "vpn", group).ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader("{}")))
			if strings.Contains(w.Body.String(), "shapes.kairos.host_api") || w.Code == http.StatusMethodNotAllowed {
				t.Errorf("%s with %s: %d %s", pattern, group, w.Code, w.Body)
			}
		}
	}
	// A request no token was read of reaches nothing.
	w := httptest.NewRecorder()
	daemon(e, &fakeHost{}).routes(true).ServeHTTP(w, httptest.NewRequest("GET", "/v1/status", nil))
	if w.Code != http.StatusForbidden {
		t.Errorf("no caller: %d", w.Code)
	}
}

// Each service named has a token of its own, its container's STOWAGE_HOST_TOKEN, which reaches its
// groups alone; what it changes is journaled with its name.
func TestEachServiceHasItsOwnToken(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	e.r, e.self = bundledInstaller(t, "1.0.0", 1, withHostAPI(spec.HostAPI{Groups: map[string][]string{"api": {spec.HostStatus, spec.HostLifecycle}, "web": {spec.HostSets}}}))
	if err := e.install(vm); err != nil {
		t.Fatal(err)
	}
	f := e.readEnv()
	api, web := get(f, "STOWAGE_HOST_TOKEN_API"), get(f, "STOWAGE_HOST_TOKEN_WEB")
	if len(api) != 64 || len(web) != 64 || api == web {
		t.Fatalf("tokens %q %q", api, web)
	}
	if _, ok := f.Get(HostTokenVar); ok {
		t.Error("one token for all is recorded")
	}
	var fc struct {
		Services map[string]struct{ Environment map[string]string }
	}
	raw, _ := os.ReadFile(filepath.Join(e.dir, FrontCompose))
	if err := yaml.Unmarshal(raw, &fc); err != nil {
		t.Fatal(err)
	}
	for svc, v := range map[string]string{"api": "${STOWAGE_HOST_TOKEN_API}", "web": "${STOWAGE_HOST_TOKEN_WEB}"} {
		if got := fc.Services[svc].Environment[HostTokenVar]; got != v {
			t.Errorf("%s is given %q", svc, got)
		}
	}
	for _, c := range []struct {
		token, method, path string
		code                int
		says                string
	}{
		{api, "GET", "/v1/status", http.StatusOK, ""},
		{web, "GET", "/v1/status", http.StatusForbidden, "does not give web"},
		{web, "POST", "/v1/reboot", http.StatusForbidden, "does not give web"},
		{web, "POST", "/v1/nftables/none/sets/none", http.StatusNotFound, ""},
		{api, "POST", "/v1/nftables/none/sets/none", http.StatusForbidden, "does not give api"},
		{api, "POST", "/v1/secrets/show", http.StatusForbidden, "run it as the operator"},
		{api + web, "GET", "/v1/status", http.StatusUnauthorized, "Bearer $STOWAGE_HOST_TOKEN"},
	} {
		if code, body := askApp(e, c.token, c.method, c.path); code != c.code || !strings.Contains(body, c.says) {
			t.Errorf("%s %s: %d %s, want %d %q", c.method, c.path, code, body, c.code, c.says)
		}
	}
	e.docker.answer = func(a string) ([]byte, bool, error) {
		return []byte("api\nweb\n"), strings.HasSuffix(a, "config --services"), nil
	}
	if code, body := askApp(e, api, "POST", "/v1/services/api/restart"); code != http.StatusOK {
		t.Fatalf("restart: %d %s", code, body)
	}
	held, err := daemon(e, &fakeHost{}).journal().read()
	if err != nil || len(held) == 0 {
		t.Fatalf("%v %v", held, err)
	}
	if last := held[len(held)-1]; last.Kind != evServiceAction || last.Via != viaApp || last.Service != "api" {
		t.Errorf("journaled %+v", last)
	}
}

// The network's changes name their service too, a revert's among them, kept through its undo.
func TestANetworkChangeNamesItsService(t *testing.T) {
	t.Parallel()
	for _, end := range []string{"confirm", "revert"} {
		h := netDaemon(t, newLink(t))
		app := asCaller(h, "edge", spec.HostNetwork)
		// The longest window (3.6 s at the test unit): a loaded host still confirms within it.
		body := NetRequest{NetConfig: NetConfig{Mode: "static", Address: "192.0.2.5/24", Gateway: "192.0.2.1", DNS: []string{"192.0.2.53"}}, RevertSecs: intp(maxRevertSecs)}
		if code := call(t, app, "POST", "/v1/network", body, nil); code != http.StatusOK {
			t.Fatalf("set: %d", code)
		}
		if code := call(t, app, "POST", "/v1/network/"+end, nil, nil); code != http.StatusOK {
			t.Fatalf("%s: %d", end, code)
		}
		held, err := h.journal().read()
		held = slices.DeleteFunc(held, func(e Event) bool { return e.Kind != evNetworkChanged })
		if err != nil || len(held) != 2 {
			t.Fatalf("%v %v", held, err)
		}
		for _, e := range held {
			if e.Via != viaApp || e.Service != "edge" {
				t.Errorf("%s: %+v", end, e)
			}
		}
	}
}

// An upgrade gives each service its token and drops those the release gives none, the one token of
// an earlier Stowage's install among them, which reaches every route until then.
func TestTheUpgradeReplacesTheOneToken(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	e.r, e.self = bundledInstaller(t, "1.0.0", 1, withHostAPI(spec.HostAPI{Every: []string{"api", "web"}}))
	if err := e.install(vm); err != nil {
		t.Fatal(err)
	}
	web := get(e.readEnv(), "STOWAGE_HOST_TOKEN_WEB")
	// As an earlier Stowage's install records it.
	const one = "0123456789abcdef"
	f := NewEnvFile()
	for _, k := range e.readEnv().Keys() {
		if k != "STOWAGE_HOST_TOKEN_API" {
			f.Set(k, get(e.readEnv(), k))
		}
	}
	f.Set(HostTokenVar, one)
	if err := f.WriteFile(filepath.Join(e.dir, envName)); err != nil {
		t.Fatal(err)
	}
	e.r, e.self = bundledInstaller(t, "2.0.0", 1, withHostAPI(spec.HostAPI{Groups: map[string][]string{"api": {spec.HostStatus}}}))
	// The new OS's daemon over the install of the earlier release: its services, their groups.
	for token, want := range map[string]int{one: http.StatusNotFound, web: http.StatusNotFound} {
		if code, body := askApp(e, token, "POST", "/v1/nftables/none/sets/none"); code != want {
			t.Errorf("before the upgrade: %d %s", code, body)
		}
	}
	if err := e.installer(vm).Upgrade(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	f = e.readEnv()
	for _, k := range []string{HostTokenVar, "STOWAGE_HOST_TOKEN_WEB"} {
		if _, ok := f.Get(k); ok {
			t.Errorf("the upgrade kept %s", k)
		}
	}
	for token, want := range map[string]int{one: http.StatusUnauthorized, web: http.StatusUnauthorized, get(f, "STOWAGE_HOST_TOKEN_API"): http.StatusOK} {
		if code, body := askApp(e, token, "GET", "/v1/status"); code != want {
			t.Errorf("after the upgrade: %d %s, want %d", code, body, want)
		}
	}
	if code, _ := askApp(e, get(f, "STOWAGE_HOST_TOKEN_API"), "POST", "/v1/reboot"); code != http.StatusForbidden {
		t.Errorf("after the upgrade, the api reboots: %d", code)
	}
}

// A table is fed through the socket only by a service given the sets' routes.
func TestSocketFedNeedsTheSetsRoutes(t *testing.T) {
	t.Parallel()
	for group, want := range map[string]bool{spec.HostSets: true, spec.HostStatus: false} {
		in := &Installer{R: testRelease(t, "1.0.0")}
		in.R.Spec.Services = map[string]spec.Service{"ingest": {}, "api": {Feeds: []string{"ingest"}}}
		in.R.Spec.Shapes.Kairos = &spec.KairosShape{HostAPI: spec.HostAPI{Groups: map[string][]string{"api": {group}}}}
		if got := in.socketFed("ingest"); got != want {
			t.Errorf("%s: %v", group, got)
		}
	}
}

// The sets two services change in one period are counted apart.
func TestTheSetChangesOfTwoServicesAreCountedApart(t *testing.T) {
	t.Parallel()
	h := netDaemon(t, newLink(t))
	_ = manualTimers(h)
	for _, svc := range []string{"a", "a", "b", "b"} {
		h.change(origin{via: viaApp, service: svc}.change(Event{Kind: evSetChanged, Target: "ingest/probes", Added: 1}), true, nil)
	}
	h.closeChanges()
	held, err := h.journal().read()
	if err != nil {
		t.Fatal(err)
	}
	added := map[string]int{}
	for _, e := range held {
		if e.Kind == evSetChanged {
			added[e.Service] += e.Added
		}
	}
	if !maps.Equal(added, map[string]int{"a": 2, "b": 2}) {
		t.Errorf("added %v", added)
	}
}

// The groups are read again once the kept installer changes, .env unchanged.
func TestTheKeptInstallersChangeIsSeen(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	if err := e.install(vm); err != nil {
		t.Fatal(err)
	}
	e.r, e.self = bundledInstaller(t, "2.0.0", 1, nil)
	h := daemon(e, &fakeHost{})
	if tokenHeld(h) == "" {
		t.Fatal("no service before")
	}
	_, other := bundledInstaller(t, "1.0.0", 1, withHostAPI(spec.HostAPI{Groups: map[string][]string{"api": {spec.HostSets}}}))
	raw, err := os.ReadFile(other)
	if err != nil {
		t.Fatal(err)
	}
	in, _ := h.run()
	if err := testutil.WriteExecutable(in.ctl(), append([]byte("another"), raw...)); err != nil {
		t.Fatal(err)
	}
	if c := h.appCallers(); len(c) != 1 || c[0].may(spec.HostStatus) || !c[0].may(spec.HostSets) {
		t.Errorf("callers %+v", c)
	}
}

// A kept installer that does not read once is read again at the next request, its file unchanged,
// and the failure is logged once.
func TestAFailedReadOfTheKeptInstallerIsNotKept(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	if err := e.install(vm); err != nil {
		t.Fatal(err)
	}
	e.r, e.self = bundledInstaller(t, "2.0.0", 1, nil)
	h := daemon(e, &fakeHost{})
	in, _ := h.run()
	raw, err := os.ReadFile(in.ctl())
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(in.ctl())
	if err != nil {
		t.Fatal(err)
	}
	// In place, at the same size and time: what the daemon stats does not change.
	write := func(content []byte) {
		t.Helper()
		f, err := os.OpenFile(in.ctl(), os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, werr := f.Write(content)
		if err := errors.Join(werr, f.Close(), os.Chtimes(in.ctl(), fi.ModTime(), fi.ModTime())); err != nil {
			t.Fatal(err)
		}
	}
	write(make([]byte, len(raw)))
	for range 2 {
		if got := tokenHeld(h); got != "" {
			t.Fatalf("answered %q of an installer that does not read", got)
		}
	}
	if n := strings.Count(e.log.String(), "no service of the installed release reaches the app socket"); n != 1 {
		t.Errorf("logged %d times:\n%s", n, e.log)
	}
	write(raw)
	if tokenHeld(h) == "" {
		t.Error("the failed read is kept")
	}
}

// The same release published again by this Stowage is a re-run on its VM: what Stowage generates
// for itself is made, the one token kept for a fallback, and a missing secret of the spec's left as it is.
func TestARerunGeneratesStowagesOwnSecrets(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	if err := e.install(vm); err != nil {
		t.Fatal(err)
	}
	f, was := NewEnvFile(), e.readEnv()
	for _, k := range was.Keys() {
		if k != "STOWAGE_HOST_TOKEN_API" && k != BackupKeyVar && k != "SESSION_SECRET" {
			f.Set(k, get(was, k))
		}
	}
	f.Set(HostTokenVar, "one")
	if err := f.WriteFile(filepath.Join(e.dir, envName)); err != nil {
		t.Fatal(err)
	}
	e.log.Reset()
	if err := e.install(vm); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	now := e.readEnv()
	for _, k := range []string{"STOWAGE_HOST_TOKEN_API", BackupKeyVar} {
		v := get(now, k)
		if len(v) != 64 || strings.Contains(e.log.String(), v) {
			t.Errorf("%s: %d digits, logged:\n%s", k, len(v), e.log)
		}
	}
	if _, ok := now.Get("SESSION_SECRET"); ok {
		t.Error("a secret of the spec's is made anew")
	}
	if get(now, HostTokenVar) != "one" {
		t.Error("the re-run dropped the token the earlier Stowage's OS reads, were the VM to fall back to it")
	}
	again := get(now, "STOWAGE_HOST_TOKEN_API")
	if err := e.install(vm); err != nil {
		t.Fatal(err)
	}
	if get(e.readEnv(), "STOWAGE_HOST_TOKEN_API") != again {
		t.Error("a second re-run made another token")
	}
}
