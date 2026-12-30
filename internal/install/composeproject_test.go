package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// projectHost is an engine holding this install's objects, another Compose project's and some
// Compose never labelled, by kind: a label filter matches as the engine's does, an object carrying
// the label with that very value. removed is every object a run removed, or a compose down.
type projectHost struct {
	objects map[string]map[string]string // kind → name → its project's label, "" for none
	removed []string
}

func newProjectHost(project string) *projectHost {
	h := &projectHost{objects: map[string]map[string]string{}}
	for _, kind := range []string{"container", "network", "volume"} {
		h.objects[kind] = map[string]string{kind + "-own": project, kind + "-others": "other", kind + "-plain": ""}
	}
	return h
}

func (h *projectHost) answer(a string) ([]byte, bool, error) {
	list := func(kind string) []byte {
		var out strings.Builder
		_, want, filtered := strings.Cut(a, "--filter label=com.docker.compose.project=")
		want, _, _ = strings.Cut(want, " ")
		for _, n := range sortedKeys(h.objects[kind]) {
			owner := h.objects[kind][n]
			switch {
			case filtered && (owner == "" || owner != want):
			case strings.Contains(a, `{{.Name}} {{.Label "com.docker.compose.project"}}`):
				fmt.Fprintf(&out, "%s %s\n", n, owner)
			default:
				fmt.Fprintf(&out, "%s\n", n)
			}
		}
		return []byte(out.String())
	}
	drop := func(kind, name string) {
		h.removed = append(h.removed, name)
		delete(h.objects[kind], name)
	}
	switch {
	case strings.HasSuffix(a, " config --format json"):
		return []byte(`{"name": "notes", "volumes": {}, "networks": {}}`), true, nil
	case strings.Contains(a, " down "):
		h.removed = append(h.removed, "compose down")
		return nil, true, nil
	case strings.HasPrefix(a, "ps "):
		return list("container"), true, nil
	case strings.HasPrefix(a, "network ls "):
		return list("network"), true, nil
	case strings.HasPrefix(a, "volume ls "):
		return list("volume"), true, nil
	case strings.HasPrefix(a, "network inspect "), strings.HasPrefix(a, "inspect "):
		_, ids, _ := strings.Cut(a, "{{end}} ")
		if strings.HasPrefix(a, "inspect ") {
			return nil, true, nil
		}
		return []byte(strings.ReplaceAll(ids, " ", "\n") + "\n"), true, nil
	case strings.HasPrefix(a, "rm --force "):
		drop("container", strings.TrimPrefix(a, "rm --force "))
		return nil, true, nil
	case strings.HasPrefix(a, "network rm "):
		drop("network", strings.TrimPrefix(a, "network rm "))
		return nil, true, nil
	case strings.HasPrefix(a, "volume rm "):
		drop("volume", strings.TrimPrefix(a, "volume rm "))
		return nil, true, nil
	}
	return nil, false, nil
}

// An install whose record does not name one Compose project tells nothing of what is its own: no
// verb removes, stops or starts anything there, whatever the shell exports (another project's name,
// here) and whatever the host holds.
func TestARecordWithoutItsComposeProjectChangesNothing(t *testing.T) {
	t.Parallel()
	const key = "COMPOSE_PROJECT_NAME"
	verbs := map[string]func(e *env) error{
		"uninstall --data": func(e *env) error {
			return e.installer(func(o *Options) { o.Yes = true }).Uninstall(context.Background(), true)
		},
		"uninstall --data --dry-run": func(e *env) error {
			return e.installer(func(o *Options) { o.DryRun = true }).Uninstall(context.Background(), true)
		},
		"uninstall": func(e *env) error {
			return e.installer(func(o *Options) { o.Yes = true }).Uninstall(context.Background(), false)
		},
		"reset-db": func(e *env) error { return e.reset(func(o *Options) { o.Yes = true }) },
		"install":  func(e *env) error { return e.install(nil) },
		"upgrade":  func(e *env) error { e.to("2.0.0", nil); return e.upgrade(nil) },
	}
	for name, c := range map[string]struct {
		lines string // in place of the record's; %s is its project
		want  string // what refuses; "" when the record names one project
	}{
		"missing":             {"", "records no COMPOSE_PROJECT_NAME"},
		"empty":               {key + "=''\n", "records no COMPOSE_PROJECT_NAME"},
		"twice, another last": {key + "='%s'\n" + key + "='other'\n", "sets COMPOSE_PROJECT_NAME twice"},
		"twice, empty last":   {key + "='%s'\n" + key + "=''\n", "sets COMPOSE_PROJECT_NAME twice"},
		"twice the same":      {key + "='%[1]s'\n" + key + "='%[1]s'\n", ""},
	} {
		for verb, run := range verbs {
			t.Run(name+"/"+verb, func(t *testing.T) {
				t.Parallel()
				e := resettable(t)
				project := get(e.readEnv(), key)
				file := filepath.Join(e.dir, envName)
				lines := c.lines
				if strings.Contains(lines, "%") {
					lines = fmt.Sprintf(lines, project)
				}
				raw := read(t, file)
				edited := strings.Replace(raw, key+"='"+project+"'\n", lines, 1)
				if err := os.WriteFile(file, []byte(edited), 0o600); err != nil {
					t.Fatal(err)
				}
				h := newProjectHost(project)
				e.docker.answer = h.answer
				e.docker.calls = nil
				err := run(e)
				if c.want == "" {
					if verb == "uninstall --data" {
						want := []string{"container-own", "compose down", "network-own", "volume-own"}
						if err != nil || !slices.Equal(h.removed, want) {
							t.Errorf("%v: removed %q\n%s", err, h.removed, e.log)
						}
					}
					return
				}
				if !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), project) {
					t.Errorf("%v", err)
				}
				if len(h.removed) > 0 || len(e.docker.ran("compose")) > 0 || !fileExists(file) || read(t, file) != edited {
					t.Errorf("removed %q, ran %d compose commands", h.removed, len(e.docker.ran("compose")))
				}
			})
		}
	}
}

// An object is a project's by its label alone: none is an empty project's, nor is one without the
// label anybody's.
func TestOwnsLabel(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		project, label string
		want           bool
	}{{"p", "p", true}, {"p", "q", false}, {"p", "", false}, {"", "", false}, {"", "p", false}} {
		if got := ownsLabel(c.project, c.label); got != c.want {
			t.Errorf("%q, labelled %q: %v", c.project, c.label, got)
		}
	}
	if f, err := projectFilter("p"); err != nil || f != "label=com.docker.compose.project=p" {
		t.Errorf("%q, %v", f, err)
	}
	if f, err := projectFilter(""); err == nil || f != "" {
		t.Errorf("no project: %q, %v", f, err)
	}
}

// Each function that lists or removes what is a project's asks the engine nothing for no project,
// whoever called it.
func TestNoProjectAsksTheEngineNothing(t *testing.T) {
	t.Parallel()
	ctx, none := context.Background(), []string{"PATH=/bin"}
	for name, f := range map[string]func(in *Installer) error{
		"removeReaders":    func(in *Installer) error { return in.removeReaders(ctx, "", false) },
		"down":             func(in *Installer) error { return in.down(ctx, none, nil) },
		"networksLeft":     func(in *Installer) error { _, err := in.networksLeft(ctx, ""); return err },
		"foundAnonymous":   func(in *Installer) error { _, err := in.foundAnonymous(ctx, ""); return err },
		"anonymousVolumes": func(in *Installer) error { _, err := in.anonymousVolumes(ctx, ""); return err },
		"remakeNetworks": func(in *Installer) error {
			return in.remakeNetworks(ctx, none, &composeModel{}, false, 1500)
		},
		"frontRunsAsAnother": func(in *Installer) error {
			_, err := in.frontRunsAsAnother(ctx, NewEnvFile(), &composeModel{}, 1)
			return err
		},
		"stackVolume": func(in *Installer) error {
			_, err := in.stackVolume(ctx, NewEnvFile(), "postgres", true)
			return err
		},
		"wipeVolumes": func(in *Installer) error {
			return in.wipeVolumes(ctx, NewEnvFile(), []string{"postgres"}, nil, nil)
		},
		"engineRead": func(in *Installer) error { return (&engineRead{in: in, m: &composeModel{}}).list(ctx) },
		"frontGateway": func(in *Installer) error {
			if a := in.frontGateway(ctx, none); a.IsValid() {
				return nil
			}
			return errNoProject
		},
	} {
		e := newEnv(t)
		e.docker.answer = newProjectHost("").answer
		if err := f(e.installer(nil)); err == nil || !strings.Contains(err.Error(), "COMPOSE_PROJECT_NAME") {
			t.Errorf("%s: %v", name, err)
		}
		if n := len(e.docker.calls); n != 0 {
			t.Errorf("%s: %d calls to the engine", name, n)
		}
	}
	// The volumes a stack does not name: no unlabelled one is an empty project's.
	e := newEnv(t)
	h := newProjectHost("p")
	h.objects["volume"][updateVolumeName("", "api")] = ""
	e.docker.answer = h.answer
	if s, err := e.installer(nil).stackVolumes(ctx, &composeModel{}, "", externals{}); err != nil || len(s.delete)+len(s.keep) != 0 {
		t.Errorf("stackVolumes: %+v, %v", s, err)
	}
}

// A rollback to a kept release whose record names no project is refused before anything changes.
func TestRollbackToARecordWithoutItsProject(t *testing.T) {
	t.Parallel()
	e := installed(t)
	e.to("2.0.0", nil)
	if err := e.upgrade(nil); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	file := filepath.Join(e.dir, PrevDir, envName)
	raw := read(t, file)
	line := projectVar + "='" + get(e.readEnv(), projectVar) + "'\n"
	if !strings.Contains(raw, line) {
		t.Fatalf("no %q in\n%s", line, raw)
	}
	if err := os.WriteFile(file, []byte(strings.Replace(raw, line, "", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	before := read(t, filepath.Join(e.dir, envName))
	e.docker.calls = nil
	if err := e.rollback(nil); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), file+" records no COMPOSE_PROJECT_NAME") || len(e.docker.ran("compose")) != 0 || read(t, filepath.Join(e.dir, envName)) != before {
		t.Errorf("%v, ran %d compose commands", err, len(e.docker.ran("compose")))
	}
}
