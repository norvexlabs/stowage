package install

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/spec"
)

// The finish check of a rotated secret (spec.Secret.FinishCheck): a one-shot container of the
// release that says, by its exit status, whether anything still needs KEY_PREVIOUS. `secrets rotate
// KEY --finish` runs it before it records anything, and drops the value on exit 0 alone.

const (
	finishAgrees  = 0 // nothing needs the previous value
	finishUnknown = 2 // the check could not tell; any other status: still needed
	// finishNoAnswer and above are no status of the check's own: a command not found or not
	// runnable (125 to 127), or ended by a signal (128 and the signal: out of memory, stopped).
	finishNoAnswer = 125
)

// finishChecks is whether a secret of the release has a finish check.
func (in *Installer) finishChecks() bool {
	return slices.ContainsFunc(in.R.Spec.Secrets, func(s spec.Secret) bool { return s.FinishCheck != nil })
}

// maxStepSaid bounds, in characters, what a refusal quotes of a step's last line.
const maxStepSaid = 300

// finishChecked is whether pass drops a previous value of sec that its finish check must agree to:
// not a --finish refused for its order (a value staged leaves no previous one), nor one run again
// with nothing left to drop.
func finishChecked(sec spec.Secret, pass string, get func(string) string) bool {
	return sec.FinishCheck != nil && pass == RotateFinish && get(PreviousVar(sec.Key)) != ""
}

// finishAwaitsData refuses a checked --finish on an install whose data is still to be restored: an
// empty database needs no old key, and the backup to come may. ends says what ends the wait.
func (in *Installer) finishAwaitsData(key, ends string) error {
	return refuse(ends, "%s is kept: the install awaits its data, which its finish_check has to read: %s; then run --finish again", PreviousVar(key), ends)
}

// finishAgreed runs sec's finish check with run, given the installer to run it with, and refuses
// unless it agrees: with the last line it wrote on standard error, as a program reading one line of a
// refusal shows it.
func (in *Installer) finishAgreed(shape string, sec spec.Secret, run func(*Installer) (int, error)) error {
	prev, again := PreviousVar(sec.Key), in.secretsCmd(shape, "rotate "+sec.Key+" --finish")
	in.O.logf("asking the release whether anything still needs %s", prev)
	said := &tailBuffer{}
	step := *in
	step.stepLog = said
	code, err := run(&step)
	if err == nil && (code < 0 || code >= finishNoAnswer) {
		err = fmt.Errorf("it ended with exit status %d: its command could not be run, or was killed", code)
		if line := lastSaid(said.Bytes()); line != "" {
			err = fmt.Errorf("%w: %s", err, line)
		}
	}
	if err != nil {
		return fmt.Errorf("%s is kept, as its finish_check did not run to its end: %w", prev, err)
	}
	why := "says it is still needed"
	switch code {
	case finishAgrees:
		return nil
	case finishUnknown:
		why = "could not tell whether it is still needed"
	}
	if line := lastSaid(said.Bytes()); line != "" {
		why += ": " + line
	}
	return refuse(again, "%s is kept: its finish_check (exit %d) %s; `%s` asks again", prev, code, why, again)
}

// lastSaid is the last line of out that says something, without terminal escapes or control
// characters, at most maxStepSaid characters.
func lastSaid(out []byte) string {
	for _, line := range slices.Backward(strings.Split(ansiRe.ReplaceAllString(strings.ToValidUTF8(string(out), ""), ""), "\n")) {
		line = strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsPrint(r) {
				return r
			}
			return ' '
		}, line))
		if line == "" {
			continue
		}
		if r := []rune(line); len(r) > maxStepSaid {
			line = string(r[:maxStepSaid]) + "…"
		}
		return line
	}
	return ""
}

// finishCheck runs sec's finish check on Docker and the VM, as a handoff's check runs, under the
// caller's lock: its exit status, or an error when it did not run to its end.
func (in *Installer) finishCheck(ctx context.Context, env *EnvFile, sec spec.Secret) (int, error) {
	runCtx, cancel := context.WithTimeout(ctx, provisionTimeout)
	defer cancel()
	return exitOf(runCtx, in.kitContainer(ctx, runCtx, env, sec.FinishCheck, nil, io.Discard, func() bool { return false }))
}

// exitOf is the exit status a one-shot step's run ended with; the error of one that did not end by
// itself (never started, stopped at its bound).
func exitOf(runCtx context.Context, err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var ec interface{ ExitCode() int }
	if errors.As(err, &ec) && runCtx.Err() == nil {
		return ec.ExitCode(), nil
	}
	return 0, err
}

// finishGrants are what a finish check's Job does in the release's namespace.
var finishGrants = [][2]string{
	{"create", "jobs.batch"}, {"delete", "jobs.batch"}, {"get", "jobs.batch"}, {"list", "jobs.batch"}, {"watch", "jobs.batch"},
	{"get", "pods"}, {"list", "pods"}, {"watch", "pods"}, {"get", "pods --subresource=log"}, {"get", "configmaps"},
}

// k8sFinishCheck runs sec's finish check as a Job of one container, its exit status read from the
// pod's: it records nothing, so it needs no account, no Secret of its own and no installer image, and
// the verb reads no registry. It takes the provision Job's name, which every release's name leaves
// room for and which a hook under way holds.
func (in *Installer) k8sFinishCheck(ctx context.Context, prefix string, sec spec.Secret) (int, error) {
	k, st := in.O.K8s, sec.FinishCheck
	if err := in.checkGrants(ctx, finishGrants, "a finish_check runs as a Job of its own", ""); err != nil {
		return 0, err
	}
	p := &k8sHookPlan{hook: &providers.ProvisionHook{Image: st.Image, Cmd: st.Cmd, Env: &st.Env}, prefix: prefix}
	if err := in.k8sReadPull(ctx, p); err != nil {
		return 0, err
	}
	env, err := in.k8sRecorded(ctx)
	if err != nil {
		return 0, err
	}
	if err := in.k8sFilesHeld(p.hook, env); err != nil {
		return 0, err
	}
	cm, err := in.configMapKeys(ctx, k.provisionName())
	if err != nil {
		return 0, err
	}
	chart := map[string]bool{}
	for _, key := range cm {
		chart[key] = true
	}
	if err := in.clearHookJob(ctx); err != nil {
		return 0, err
	}
	in.O.logf("the Job %s runs the finish_check of %s", k.hookJob(), sec.Key)
	err = in.createJob(ctx, in.finishJobObject(p, env, chart))
	if err != nil && strings.Contains(err.Error(), "AlreadyExists") {
		return 0, err // another run's, made since clearHookJob: not this one's to delete
	}
	var pod *k8sJob
	if err == nil {
		// The step's own end, not the pod's: a container the namespace injects (a mesh's proxy) may
		// run on.
		pod, err = in.awaitJobPod(ctx, func(p *k8sJob) bool { return p.podEnded() || stepExit(p) != nil })
	}
	// Removed whatever happened: a create whose answer was lost may have made it.
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
	defer cancel()
	if derr := in.deleteHookJob(dctx); derr != nil {
		in.O.logf("the Job %s could not be deleted: `kubectl delete job %s %s` (%v)", k.hookJob(), k.hookJob(), k.kubectlWhere(), derr)
	}
	if err != nil {
		return 0, err
	}
	// A program told to stop may exit 0 with its work half done: no answer.
	if why := pod.Status.Reason; why != "" || pod.Metadata.DeletionTimestamp != "" {
		return 0, fmt.Errorf("the pod %s was stopped (%s)", pod.Metadata.Name, cmp.Or(why, "deleted: its deadline, its node drained, or by hand"))
	}
	if code := stepExit(pod); code != nil {
		return *code, nil
	}
	return 0, fmt.Errorf("the pod %s ended (%s) without its container's exit status", pod.Metadata.Name, pod.Status.Phase)
}

// stepExit is the exit status of the pod's step, nil while it has none: by its container's name, as
// the end of one the namespace injects says nothing.
func stepExit(pod *k8sJob) *int {
	for _, c := range pod.Status.ContainerStatuses {
		if t := c.State.Terminated; c.Name == "provision" && t != nil {
			return &t.ExitCode
		}
	}
	return nil
}

// finishJobObject is the provision Job (hookJobObject) with the step's container alone, run as the
// image's command: no step of the installer's, no token, nothing to record.
func (in *Installer) finishJobObject(p *k8sHookPlan, env map[string]string, chart map[string]bool) map[string]any {
	job := in.hookJobObject(p, env, nil, chart, nil)
	js := job["spec"].(map[string]any)
	js["activeDeadlineSeconds"] = int(provisionTimeout / time.Second)
	pod := js["template"].(map[string]any)["spec"].(map[string]any)
	delete(pod, "initContainers")
	delete(pod, "serviceAccountName")
	step := pod["containers"].([]any)[0].(map[string]any)
	step["command"] = p.hook.Cmd
	pod["containers"] = []any{step}
	named := func(names ...string) func(any) bool {
		return func(v any) bool { return !slices.Contains(names, v.(map[string]any)["name"].(string)) }
	}
	step["volumeMounts"] = slices.DeleteFunc(step["volumeMounts"].([]any), named("tmp", "inputs"))
	pod["volumes"] = slices.DeleteFunc(pod["volumes"].([]any), named("tmp", "inputs"))
	return job
}
