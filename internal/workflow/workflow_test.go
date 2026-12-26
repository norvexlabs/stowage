package workflow

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/identity"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/testutil"
)

var nodes = []string{"release", "image/api", "image/front", "os-bundle", "disk/raw", "disk/qcow2"}

func options() Options {
	return Options{Dir: ".", Spec: "stowage.yaml", Channel: "stable", Nodes: nodes, Stowage: "0.76.0", SHA256: strings.Repeat("ab", 32)}
}

// project is the minimal example released by a workflow, change applied to its spec.
func project(t *testing.T, change func(root string)) *spec.Spec {
	t.Helper()
	root := testutil.CopyExample(t, "minimal")
	set(t, root, []string{"registry", "prefix"}, "ghcr.io/acme/notes")
	set(t, root, []string{"registry", "push"}, map[string]any{"provider": "token", "user": "acme", "token_env": "NOTES_PUSH_TOKEN"})
	set(t, root, []string{"registry", "pull"}, map[string]any{"provider": "none"})
	set(t, root, []string{"signing"}, []any{keyless()})
	set(t, root, []string{"registry", "delete"}, map[string]any{"provider": "github"})
	if change != nil {
		change(root)
	}
	s, err := spec.Load(filepath.Join(root, "stowage.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// set gives the spec's key at path the value v, made when missing.
func set(t *testing.T, root string, path []string, v any) {
	t.Helper()
	file := filepath.Join(root, "stowage.yaml")
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	at := doc
	for _, k := range path[:len(path)-1] {
		at = at[k].(map[string]any)
	}
	at[path[len(path)-1]] = v
	if raw, err = yaml.Marshal(doc); err == nil {
		err = os.WriteFile(file, raw, 0o644)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func keyless() map[string]any {
	return map[string]any{"provider": "cosign-keyless", "issuer": identity.GitHubIssuer, "repository": "acme/notes",
		"repository_id": 1, "owner_id": 2, "workflow": "release.yml", "tag": "v{v}"}
}

type step struct {
	ID   string
	Uses string
	If   string
	Run  string
	With map[string]any
	Env  map[string]string
}

type ghJob struct {
	Needs       any
	If          string
	Uses        string
	Environment string
	Permissions map[string]string
	Concurrency map[string]any
	Steps       []step
	Outputs     map[string]string
}

type file struct {
	On          map[string]any
	Concurrency map[string]any
	Permissions map[string]string
	Jobs        map[string]ghJob
}

func parse(t *testing.T, raw []byte) file {
	t.Helper()
	var f file
	if err := yaml.Unmarshal(raw, &f); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	return f
}

// A release published while another's jobs run changes what theirs find in the registry: one runs at a
// time, whole. A yank waits for no build.
func TestOneReleaseRunsAtATime(t *testing.T) {
	t.Parallel()
	files, err := Generate(project(t, nil), options())
	if err != nil {
		t.Fatal(err)
	}
	c := parse(t, files["release.yml"]).Concurrency
	if c["group"] != "${{ inputs.action == 'yank' && format('stowage-yank-notes-{0}', github.run_id) || 'stowage-release-notes' }}" || c["cancel-in-progress"] != false || c["queue"] != "max" {
		t.Errorf("%v", c)
	}
}

// The rights of each job are the design: one that builds or reads built content only reads, one that
// writes or signs runs the published stowage on parts, and nothing else of the project.
func TestTheJobsThatWriteRunNoProjectCode(t *testing.T) {
	t.Parallel()
	files, err := Generate(project(t, nil), options())
	if err != nil {
		t.Fatal(err)
	}
	f := parse(t, files["release.yml"])
	if f.Permissions == nil || len(f.Permissions) != 0 {
		t.Errorf("the workflow's own permissions: %v", f.Permissions)
	}
	writers := []string{"promote", "publish", "yank"}
	for id, j := range f.Jobs {
		writes := false
		for _, v := range j.Permissions {
			writes = writes || v == "write"
		}
		// One writes at a time, and GitHub cancels none that waits.
		if c := j.Concurrency; writes && (c["group"] != "stowage-publish-notes" || c["cancel-in-progress"] != false || c["queue"] != "max") {
			t.Errorf("%s: concurrency %v", id, c)
		}
		// The approval holds no turn: a yank would wait for the approval of a release beside it.
		if approve := id == "approve"; approve != (j.Environment == "release") || approve && (j.Concurrency != nil || j.Permissions == nil || len(j.Permissions) != 0) {
			t.Errorf("%s: environment %q, concurrency %v, permissions %v", id, j.Environment, j.Concurrency, j.Permissions)
		}
		if needs, _ := j.Needs.([]any); writes && (!slices.Contains(needs, any("approve")) || !strings.Contains(j.If, "needs.approve.result == 'success'")) {
			t.Errorf("%s writes with no approval: needs %v, if %q", id, j.Needs, j.If)
		}
		if writes != slices.Contains(writers, id) {
			t.Errorf("%s: permissions %v in the environment %q", id, j.Permissions, j.Environment)
		}
		var runs strings.Builder
		for _, s := range j.Steps {
			runs.WriteString(s.Run)
			if s.Uses != "" && !regexp.MustCompile(`^[a-z-]+/[a-z-]+@[0-9a-f]{40}$`).MatchString(s.Uses) {
				t.Errorf("%s: %s is not pinned by commit", id, s.Uses)
			}
			// What a person or a tag gives reaches a script as a variable, never as its text.
			if strings.Contains(s.Run, "${{") {
				t.Errorf("%s: a script holds an expression:\n%s", id, s.Run)
			}
		}
		if builds := strings.Contains(runs.String(), " build ") || strings.Contains(runs.String(), " inspect "); builds == writes && id != "verify" && id != "tag" && id != "approve" {
			t.Errorf("%s: builds %v, writes %v", id, builds, writes)
		}
	}
	// Each part goes to the last job by the digest of the job that made it.
	var ship step
	var ids []string
	for _, s := range f.Jobs["publish"].Steps {
		if all := s.With["artifact-ids"]; all != nil {
			for id := range strings.SplitSeq(all.(string), ",") {
				ids = append(ids, strings.TrimSpace(id))
			}
		}
	}
	for _, s := range f.Jobs["publish"].Steps {
		if strings.Contains(s.Run, " ship ") {
			ship = s
		}
	}
	for _, n := range append(slices.Clone(nodes), "inspect") {
		id := strings.ReplaceAll(n, "/", "-")
		env := strings.ToUpper(strings.ReplaceAll(id, "-", "_"))
		if !strings.Contains(ship.Run, `--expect "`+n+`=$`+env+`"`) || ship.Env[env] != "${{ needs."+id+".outputs.part }}" {
			t.Errorf("publish does not expect %s: %q\n%s", n, ship.Env[env], ship.Run)
		}
		// It is downloaded by the id that job's upload gave.
		if want := "${{ needs." + id + ".outputs.artifact }}"; !slices.Contains(ids, want) {
			t.Errorf("publish does not download %s: %q", n, ids)
		}
		if got := f.Jobs[id].Outputs["artifact"]; got != "${{ steps.kept.outputs.artifact-id }}" || !slices.ContainsFunc(f.Jobs[id].Steps, func(s step) bool { return s.ID == "kept" }) {
			t.Errorf("%s gives no id of its part: %q", id, got)
		}
	}
	if v := parse(t, files[VerifyFile("notes")]); v.Jobs["verify"].Permissions["packages"] != "read" || v.On["schedule"] == nil {
		t.Errorf("the scheduled workflow: %+v", v)
	}
}

// Every job waits only for jobs there are, and an on-demand disk's skips it.
func TestJobsFollowTheSpec(t *testing.T) {
	t.Parallel()
	o := options()
	o.Nodes = []string{"release", "image/a.b", "image/a_b", "image/a-b", "image/web"}
	files, err := Generate(project(t, func(root string) {
		set(t, root, []string{"images", "web"}, map[string]any{"context": "web", "dockerfile": "web/Dockerfile", "untracked": []any{map[string]any{"path": "web/app.dmg", "required": true}}})
		set(t, root, []string{"registry", "pull"}, map[string]any{"provider": "token", "user": "r", "token_env": "NOTES_PULL"})
	}), o)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "release-untracked.yml", files["release.yml"])
	f := parse(t, files["release.yml"])
	for id, j := range f.Jobs { // a step's variables are its own: two of one name make the file invalid
		for _, s := range j.Steps {
			if strings.Contains(s.Run, " ship ") && (s.Env["IMAGE_A_B"] == "" || s.Env["IMAGE_A_B_"] == "" || s.Env["IMAGE_A_B__"] == "") {
				t.Errorf("%s: %v", id, s.Env)
			}
			if s.With["name"] == "untracked" && s.If != "${{ needs.untracked.outputs.sha256 != '' }}" {
				t.Errorf("%s: downloads untracked files that may not be made: %q", id, s.If)
			}
		}
	}
	for _, id := range []string{"image-a_b", "image-a_b_", "image-a-b", "image-web", "untracked"} {
		if _, ok := f.Jobs[id]; !ok {
			t.Errorf("no job %s", id)
		}
	}
	for id, j := range f.Jobs {
		needs, _ := j.Needs.([]any)
		if one, ok := j.Needs.(string); ok {
			needs = []any{one}
		}
		for _, n := range needs {
			if _, ok := f.Jobs[n.(string)]; !ok {
				t.Errorf("%s needs %v, which is no job", id, n)
			}
		}
		if id != "untracked" && !strings.Contains(string(files["release.yml"]), "secrets.NOTES_PULL") {
			t.Error("the pull account is not given")
		}
	}
	// The release's inputs hold the untracked files: they are made before it, and every job that plans
	// the release takes them.
	for id, j := range f.Jobs {
		plans, takes := false, false
		for _, s := range j.Steps {
			plans = plans || strings.Contains(s.Run, " build ") || strings.Contains(s.Run, " inspect ") || strings.Contains(s.Run, " ship ") || strings.Contains(s.Run, " promote ")
			takes = takes || s.With["name"] == "untracked"
		}
		needs, _ := j.Needs.([]any)
		if plans != takes || plans != slices.Contains(needs, any("untracked")) {
			t.Errorf("%s: plans the release %v, takes the untracked files %v, needs %v", id, plans, takes, needs)
		}
	}
	if s := string(files["release.yml"]); strings.Contains(s, "inputs.disks") || !strings.Contains(s, "for f in web/app.dmg;") || !strings.Contains(s, "uses: ./.github/workflows/untracked-notes.yml") {
		t.Error("the untracked files, or disks there are not")
	}
	files, err = Generate(project(t, nil), options())
	if err != nil {
		t.Fatal(err)
	}
	if f = parse(t, files["release.yml"]); !strings.Contains(f.Jobs["disk-raw"].If, "needs.tag.outputs.disks == 'true'") || strings.Contains(f.Jobs["os-bundle"].If, "disks") {
		t.Errorf("a disk is made on demand: %q %q", f.Jobs["disk-raw"].If, f.Jobs["os-bundle"].If)
	}
	// Whether disks are asked is decided once: publish and each disk's job read one answer.
	if s := string(files["release.yml"]); strings.Count(s, "vars.STOWAGE_DISKS") != 1 || strings.Count(s, "inputs.disks") != 1 {
		t.Error("the disks are decided in more than one job")
	}
	for _, id := range []string{"disk-raw", "disk-qcow2", "publish"} {
		if !slices.Contains(f.Jobs[id].Needs.([]any), any("tag")) {
			t.Errorf("%s reads the job tag's answer and does not need it", id)
		}
	}
	// A need that was skipped (a project's untracked workflow with nothing to make) skips no job
	// after it: without a status function GitHub adds success(), which a skipped need fails.
	for id, j := range f.Jobs {
		if j.Needs != nil && !strings.Contains(j.If, "!cancelled()") {
			t.Errorf("%s: %q", id, j.If)
		}
	}
	files, err = Generate(project(t, func(root string) {
		set(t, root, []string{"shapes", "kairos", "disks"}, "always")
	}), options())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(files["release.yml"]), "inputs.disks") {
		t.Error("disks: always, and a disk waits to be asked")
	}
}

func TestTagPattern(t *testing.T) {
	t.Parallel()
	for form, want := range map[string]string{"v{v}": "v*", "app/v{v}": "app/v*", "a+b-{v}+c": `a\+b-*\+c`} {
		if got := tagPattern(form); got != want {
			t.Errorf("%s: %s, want %s", form, got, want)
		}
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	with := func(path []string, v any) func(string) {
		return func(root string) { set(t, root, path, v) }
	}
	other := func(k string, v any) []any { m := keyless(); m[k] = v; return []any{m} }
	for name, c := range map[string]struct {
		change func(string)
		opt    func(*Options)
		want   string
	}{
		"no keyless":     {with([]string{"signing"}, []any{map[string]any{"provider": "none"}}), nil, "list cosign-keyless"},
		"a key too":      {with([]string{"signing"}, []any{keyless(), map[string]any{"provider": "cosign-key", "keys": []string{"env://K"}, "public_keys": []string{"cosign.pub"}}}), nil, "holds no key"},
		"its name taken": {with([]string{"signing"}, other("workflow", VerifyFile("notes"))), nil, "name it release.yml"},
		"not ghcr":       {with([]string{"registry", "prefix"}, "registry.example.com/notes"), nil, "is not on ghcr.io"},
		"no token":       {with([]string{"registry", "push"}, map[string]any{"provider": "docker-config"}), nil, "registry.push: docker-config is not token"},
		"one token":      {with([]string{"registry", "pull"}, map[string]any{"provider": "token", "user": "r", "token_env": "NOTES_PUSH_TOKEN"}), nil, "never the publisher's"},
		"a step's name":  {with([]string{"registry", "push"}, map[string]any{"provider": "token", "user": "r", "token_env": "RELEASE"}), nil, "registry.push: token_env RELEASE is a variable"},
		"an image's":     {with([]string{"registry", "pull"}, map[string]any{"provider": "token", "user": "r", "token_env": "IMAGE_API"}), nil, "registry.pull: token_env IMAGE_API is a variable"},
		"a GitHub name":  {with([]string{"registry", "pull"}, map[string]any{"provider": "token", "user": "r", "token_env": "GITHUB_PULL"}), nil, "GitHub takes none beginning with GITHUB_"},
		"pull by file":   {with([]string{"registry", "pull"}, map[string]any{"provider": "docker-config"}), nil, "neither none nor token"},
		"another delete": {with([]string{"registry", "delete"}, map[string]any{"provider": "github", "token_env": "PAT"}), nil, "one token, its own"},
		"command scheme": {with([]string{"version", "scheme"}, map[string]any{"provider": "command", "cmd": []string{"./s"}}), nil, "use a built-in scheme"},
		"ghcr deletes": {func(root string) { // a project with no disk too: a yank deletes
			set(t, root, []string{"shapes", "kairos"}, nil)
			set(t, root, []string{"registry", "delete"}, map[string]any{"provider": "oci"})
		}, nil, "delete: { provider: github }"},
		"since":          {nil, func(o *Options) { o.Since = "yesterday" }, "is not a day"},
		"spec path":      {nil, func(o *Options) { o.Spec = "a b.yaml" }, `path "a b.yaml"`},
		"directory":      {nil, func(o *Options) { o.Dir = "a b" }, `path "a b"`},
		"channel":        {nil, func(o *Options) { o.Channel = "nope" }, `channel "nope" is not declared`},
		"sum":            {nil, func(o *Options) { o.SHA256 = "x" }, "SHA-256"},
		"untracked path": {with([]string{"images", "api"}, map[string]any{"context": "api", "dockerfile": "api/Dockerfile", "untracked": []any{map[string]any{"path": "a b"}}}), nil, "images.api.untracked"},
	} {
		o := options()
		if c.opt != nil {
			c.opt(&o)
		}
		if _, err := Generate(project(t, c.change), o); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// A spec of another name, a project in a directory and a day releases are verified from reach every
// command, and the first line says whose the file is.
func TestTheSpecsPath(t *testing.T) {
	t.Parallel()
	o := options()
	o.Dir, o.Spec, o.Since, o.Args = "apps/notes", "apps/notes/edge.yaml", "2026-12-01", " --since 2026-12-01"
	files, err := Generate(project(t, nil), o)
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range files {
		if spec, ok := WrittenFor(b); !ok || spec != o.Spec {
			t.Errorf("%s: written for %q %v", name, spec, ok)
		}
		s := string(b)
		if strings.Count(s, `stowage -C "`) != strings.Count(s, `stowage -C "apps/notes" -f "apps/notes/edge.yaml" `) {
			t.Errorf("%s: a command without the spec", name)
		}
	}
	golden(t, "verify-since.yml", files[VerifyFile("notes")])
	if _, ok := WrittenFor([]byte("name: mine\n")); ok {
		t.Error("another hand's file")
	}
}

// The files are what the golden ones hold: a change to them is read as a diff.
func TestGolden(t *testing.T) {
	t.Parallel()
	files, err := Generate(project(t, nil), options())
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range files {
		golden(t, name, got)
	}
}

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != string(got) {
		t.Errorf("%s differs from testdata: UPDATE_GOLDEN=1 go test ./internal/workflow", name)
	}
}
