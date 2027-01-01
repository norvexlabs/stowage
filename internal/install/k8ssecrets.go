package install

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/spec"
)

// restoreAwaitedLabel marks the provision hook's outputs Secret a `k8s install --secrets` wrote
// the values of another install into: they belong to that install's data, so no deploy runs the
// hook until `k8s provision` (the operator, the backup loaded) does, which removes the label. Set
// by a merge patch, it is no field the installer's server-side applies own, which keep it.
const restoreAwaitedLabel = "stowage.dev/restore-awaited"

// K8sExportSecrets is the release's secrets as `secrets export` writes them on Docker (one
// format, SecretsFile): the spec's secrets and the secret inputs on Kubernetes its Secrets hold,
// its other inputs (given), and what the provision hook returned, encrypted to recipients. The pull Secret, the operator's
// credential, is never in it; the front's CA neither (the chart's ingress owns the certificate).
func (in *Installer) K8sExportSecrets(ctx context.Context, recipients []string) ([]byte, error) {
	in.kube = true
	// The keys first: a refusal reads nothing from the cluster.
	if _, err := parseRecipients(recipients, maxRecipients); err != nil {
		return nil, refusal("", err)
	}
	rec, err := in.k8sRecordedHere(ctx, "export")
	if err != nil {
		return nil, err
	}
	f := newExport(in.R.Spec.Name)
	for _, k := range sortedKeys(rec) {
		if v := rec[k]; v != "" && in.secretKey(k) {
			f.Secrets[k] = v
		}
	}
	// Its other inputs too; no TLS material: the chart's ingress owns the certificate, and the
	// client CA is the Docker front's alone.
	if inputs := in.exportedInputs(func(k string) (string, bool) { v, ok := rec[k]; return v, ok }, in.k8sDerived(rec)); inputs != nil {
		f.Given = &Given{Project: in.R.Spec.Name, Inputs: inputs}
	}
	outs, err := in.readSecret(ctx, in.O.K8s.provisionName())
	if err != nil {
		return nil, err
	}
	for _, k := range sortedKeys(outs) {
		if f.Provision == nil {
			f.Provision = map[string]string{}
		}
		f.Provision[k] = outs[k]
	}
	in.O.logf("exporting %d secret(s) of release %s in %s and %d value(s) the provision hook returned", len(f.Secrets), in.O.K8s.Release, in.O.K8s.Namespace, len(f.Provision))
	return encryptSecrets(f, in.R.Ctl()+" k8s", recipients, in.exportShrink())
}

// k8sUseSecrets reads --secrets for a first install on Kubernetes, as Docker's install does
// (readSecrets, useSecrets); a front CA in the file is left out, said.
func (in *Installer) k8sUseSecrets() error {
	if in.O.Secrets == nil {
		return nil
	}
	f, err := in.readSecrets(in.O.Secrets)
	if err != nil {
		return err
	}
	if f.FrontCA != nil {
		in.O.logf("--secrets: front_ca left out: on Kubernetes the chart's ingress owns the certificate")
	}
	if f.Front != nil {
		in.O.logf("--secrets: front left out: on Kubernetes the chart's ingress owns TLS")
	}
	in.useSecrets(f)
	return in.takeExportGiven(f, in.k8sExportInputLeft, false, in.useK8sGiven)
}

// k8sExportInputLeft is why the Kubernetes install leaves out the input key of an export's given
// section, "" when it takes it: one this release does not declare, or not on Kubernetes (a route's
// domain is the chart's).
func (in *Installer) k8sExportInputLeft(key string) string {
	if i, ok := in.R.Spec.Input(key); !ok || !i.OnKubernetes() {
		return fmt.Sprintf("is no input of %s %s on Kubernetes", in.R.Spec.Name, in.R.Manifest.ProjectVersion)
	}
	return ""
}

// k8sRestoredOutputs is the merge of the provision hook's outputs Secret --secrets makes: each
// value the hook returned on the install the file came from, any other key the Secret holds
// removed; nil when the file gives none, or the release runs no hook (said). An export given to a
// release with a finish check (finishChecks) makes one without a value too: written, it marks the
// release as awaiting its data, which the check has to read. Read before anything
// changes: a value no variable can hold, or another tool's Secret of that name, refuses the run.
func (in *Installer) k8sRestoredOutputs(ctx context.Context) (map[string]*string, error) {
	if in.restored == nil {
		return nil, nil
	}
	var awaits map[string]*string // nil: the release awaits nothing
	if in.restored.Export && in.finishChecks() {
		held, err := in.readSecret(ctx, in.O.K8s.provisionName())
		if err != nil {
			return nil, err
		}
		awaits = map[string]*string{}
		for k := range held {
			awaits[k] = nil
		}
	}
	if len(in.restored.Provision) == 0 {
		return awaits, nil
	}
	h, err := in.hook()
	if err != nil {
		return nil, err
	}
	if h == nil {
		in.O.logf("--secrets: %s %s runs no provision hook: its values in the file are left out", in.R.Spec.Name, in.R.Manifest.ProjectVersion)
		return awaits, nil
	}
	var bad []string
	for _, k := range sortedKeys(in.restored.Provision) {
		if !providers.EnvName.MatchString(k) {
			bad = append(bad, fmt.Sprintf("%s: not a variable name", k))
		} else if err := spec.CheckEnvValue(in.restored.Provision[k]); err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", k, err))
		}
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("--secrets: provision: %s", strings.Join(bad, "; "))
	}
	held, err := in.readSecret(ctx, in.O.K8s.provisionName())
	if err != nil {
		return nil, err
	}
	change := map[string]*string{}
	for k := range held {
		change[k] = nil
	}
	for k, v := range in.restored.Provision {
		change[k] = &v
	}
	return change, nil
}

// givesValue is whether change (k8sRestoredOutputs) writes a value, not only the wait.
func givesValue(change map[string]*string) bool {
	for _, v := range change {
		if v != nil {
			return true
		}
	}
	return false
}

// k8sForgetWait deletes the outputs Secret an install given --secrets wrote before it stopped
// (k8sWriteRestoredOutputs), on a first install that is given none: its data never comes, and its
// values are another install's.
func (in *Installer) k8sForgetWait(ctx context.Context) error {
	k := in.O.K8s
	in.O.logf("deleting the Secret %s an install with --secrets that stopped left", k.provisionName())
	_, err := in.kubectl(ctx, Cmd{Args: []string{"delete", "secret", k.provisionName(), "--ignore-not-found"}})
	return err
}

// k8sWriteRestoredOutputs writes change (k8sRestoredOutputs) into the provision hook's outputs
// Secret, created when missing, with restoreAwaitedLabel in the same patch: no failure leaves the
// values without the wait. namespace creates the release's namespace with it (as applySecrets).
func (in *Installer) k8sWriteRestoredOutputs(ctx context.Context, change map[string]*string, namespace bool) error {
	if change == nil {
		return nil
	}
	k := in.O.K8s
	var items []any
	if namespace {
		items = append(items, k8sObject{APIVersion: "v1", Kind: "Namespace", Metadata: k8sMeta{Name: k.Namespace}})
	}
	list, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": append(items, in.secretObject(k.provisionName(), "Opaque", nil))})
	if err != nil {
		return err
	}
	if _, err := in.kubectl(ctx, Cmd{Args: []string{"apply", "--server-side", "--field-manager", managedBy, "--filename", "-"}, Stdin: bytes.NewReader(list)}); err != nil {
		return err
	}
	if err := in.patchSecret(ctx, k.provisionName(), map[string]any{"metadata": map[string]any{"labels": map[string]any{restoreAwaitedLabel: "true"}}, "data": patchData(change)}); err != nil {
		return err
	}
	if !givesValue(change) {
		in.O.logf("--secrets: the release awaits the data of the install the file came from (label %s on the Secret %s): load its backup into the release's database, then `%s` ends the wait",
			restoreAwaitedLabel, k.provisionName(), in.k8sCtl("provision"))
		return nil
	}
	in.O.logf("--secrets: the provision hook's values %s are in the Secret %s; they belong to the data of the install the file came from, so the hook waits for its backup: load it into the release's database, then `%s` runs the hook",
		strings.Join(sortedKeys(in.restored.Provision), ", "), k.provisionName(), in.k8sCtl("provision"))
	return nil
}

// k8sRestoreAwaited reports whether the outputs Secret carries restoreAwaitedLabel: a deploy then
// leaves the hook unrun.
func (in *Installer) k8sRestoreAwaited(ctx context.Context) (bool, error) {
	_, labels, err := in.readSecretLabeled(ctx, in.O.K8s.provisionName())
	if err != nil {
		return false, err
	}
	return labels[restoreAwaitedLabel] != "", nil
}

// k8sAwaitsData reports whether the release awaits its data: it has a provision hook, or
// a finish check, and the outputs Secret carries restoreAwaitedLabel. helm then judges no readiness (no --wait, no
// rollback on failure), nor does a restart of the workloads, which that data may hold.
func (in *Installer) k8sAwaitsData(ctx context.Context) (bool, error) {
	if h, err := in.hook(); err != nil || h == nil && !in.finishChecks() {
		return false, err
	}
	awaited, err := in.k8sRestoreAwaited(ctx)
	if err != nil {
		return false, fmt.Errorf("the Secret %s, which says whether the release awaits its data, could not be read: %w", in.O.K8s.provisionName(), err)
	}
	return awaited, nil
}

// k8sRestoreDone removes restoreAwaitedLabel once `k8s provision` ran the hook, if any: the data is what
// the operator chose.
func (in *Installer) k8sRestoreDone(ctx context.Context) error {
	if err := in.patchSecret(ctx, in.O.K8s.provisionName(), map[string]any{"metadata": map[string]any{"labels": map[string]any{restoreAwaitedLabel: nil}}}); err != nil {
		return fmt.Errorf("the label %s could not be removed from the Secret %s (%w): the release still awaits its data, no deploy runs its provision hook and no finish_check agrees until it is (`kubectl label secret %s %s- %s`)",
			restoreAwaitedLabel, in.O.K8s.provisionName(), err, in.O.K8s.provisionName(), restoreAwaitedLabel, in.O.K8s.kubectlWhere())
	}
	return nil
}
