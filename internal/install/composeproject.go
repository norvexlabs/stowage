package install

import (
	"errors"
	"fmt"
	"path/filepath"
)

// projectVar names, in an install's .env, its Compose project: what tells its containers, networks
// and volumes from every other's on the host, by projectLabel.
const projectVar = "COMPOSE_PROJECT_NAME"

// projectLabel is the label Compose gives what it makes for a project.
const projectLabel = "com.docker.compose.project"

// ownsLabel reports whether an object whose projectLabel is label is the Compose project project's.
// An object without the label (label empty) is nobody's, and no project (empty) owns any.
func ownsLabel(project, label string) bool { return project != "" && label == project }

var errNoProject = errors.New("the install's Compose project (" + projectVar + ") is not known: nothing on the host can be told to be its own")

// projectFilter is the engine's filter listing what ownsLabel tells is project's; an error for no
// project, never a filter on an empty label.
func projectFilter(project string) (string, error) {
	if project == "" {
		return "", errNoProject
	}
	return "label=" + projectLabel + "=" + project, nil
}

// checkProject refuses env, the record at path, when it does not name one Compose project: every
// verb tells what is the install's by it, and Compose would take another name, the shell's or the
// directory's.
func checkProject(path string, env *EnvFile) error {
	project, _ := env.Get(projectVar)
	why := "records no " + projectVar
	switch {
	case env.projectTwice:
		why = "sets " + projectVar + " twice, to different names"
	case project != "":
		return nil
	}
	dir := filepath.Dir(path)
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	name, _ := env.Get(recordKey)
	line := fmt.Sprintf("%s='%s'", projectVar, projectName(name, dir))
	return refuse("give "+path+" the one line it was installed with, "+line+" for an install made in "+dir+" (`docker compose ls --all` lists the projects)",
		"%s %s: which containers, networks and volumes are the install's cannot be told, so nothing is changed. Give it the one line it was installed with: %s for an install made in %s (`docker compose ls --all` lists the projects)", path, why, line, dir)
}

// composeProject is the Compose project env, the install's record, names; refused when it names none.
func (in *Installer) composeProject(env *EnvFile) (string, error) {
	project, _ := env.Get(projectVar)
	return project, checkProject(in.path(envName), env)
}
