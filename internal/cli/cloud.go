package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/norvexlabs/stowage/internal/cloud"
	"github.com/norvexlabs/stowage/internal/install"
	"github.com/norvexlabs/stowage/internal/keyless"
	"github.com/norvexlabs/stowage/internal/project"
	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/publish"
	"github.com/norvexlabs/stowage/internal/spec"
)

// clouds are the settings of each cloud of cloud_publish (nil for one without any) and, when one
// has some, the uploader that registers its images, working under cache: refused when tofu is not
// on PATH, which ship and promote check before anything is built.
func (o *options) clouds(p *project.Project, cache string) (publish.CloudUploader, map[string]map[string]string, error) {
	up, vars := o.cloud, map[string]map[string]string{}
	for _, c := range p.Spec.Shapes.Kairos.CloudPublish {
		v, err := cloud.Vars(c, o.getenv)
		if err != nil {
			return nil, nil, err
		}
		vars[c] = v
		if v == nil || up != nil {
			continue
		}
		if _, err := exec.LookPath("tofu"); err != nil {
			return nil, nil, fmt.Errorf("cloud %s: its settings are set, and OpenTofu registers its image: tofu is not on PATH (opentofu.org)", c)
		}
		up = &cloud.Uploader{WorkDir: filepath.Join(cache, "stowage", "cloud"), Env: cloudEnv(p), Log: o.err, Tofu: o.azureToken(p, runTofu)}
	}
	return up, vars, nil
}

// cloudEnv is OpenTofu's environment when it registers cloud images: the publisher's, less what
// only Stowage reads (STOWAGE_*, the registry accounts' tokens), cosign's secrets (COSIGN_*, an
// env:// signing key, Vault's VAULT_* for a hashivault:// one), the job's right to an identity
// token when the project signs with it (ACTIONS_ID_TOKEN_*, which azurerm reads too, else kept), which a cloud's provider never needs, and OpenTofu's own settings (TF_*:
// a data directory, extra arguments or a workspace would change what the module does).
func cloudEnv(p *project.Project) []string {
	hide := map[string]bool{}
	for _, c := range []spec.Provider{p.Spec.Registry.Push, p.Spec.Registry.Pull} {
		if c.Name == "token" {
			if t, err := providers.Token(c); err == nil {
				hide[t.TokenEnv] = true
			}
		}
	}
	vault := false
	if c, err := providers.SigningKeys(p.Spec.Signing); err == nil {
		for _, k := range c.Keys {
			if v, ok := strings.CutPrefix(k, "env://"); ok {
				hide[v] = true
			}
			vault = vault || strings.HasPrefix(k, "hashivault://")
		}
	}
	id, _ := providers.SigningIdentity(p.Spec.Signing) // a spec it refuses signed nothing: refused before
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return hide[k] || strings.HasPrefix(k, "STOWAGE_") || strings.HasPrefix(k, "COSIGN_") || strings.HasPrefix(k, "TF_") ||
			id != nil && strings.HasPrefix(k, "ACTIONS_ID_TOKEN_") ||
			vault && strings.HasPrefix(k, "VAULT_")
	})
}

// azureToken is run with, for a project signing with its workflow whose job logs in to Azure by OIDC
// (ARM_USE_OIDC, no token of its own given), a token for Azure asked at each run: cloudEnv hides
// the job's right to ask for one, with which it would sign too, and one asked before the disks
// are built has ended by now.
func (o *options) azureToken(p *project.Project, run func(context.Context, []string, []string, io.Writer) ([]byte, error)) func(context.Context, []string, []string, io.Writer) ([]byte, error) {
	id, _ := providers.SigningIdentity(p.Spec.Signing)
	oidc, _ := strconv.ParseBool(o.getenv("ARM_USE_OIDC"))
	if id == nil || !oidc || o.getenv("ACTIONS_ID_TOKEN_REQUEST_URL") == "" ||
		o.getenv("ARM_OIDC_TOKEN")+o.getenv("ARM_OIDC_TOKEN_FILE_PATH")+o.getenv("ARM_OIDC_REQUEST_TOKEN") != "" {
		return run
	}
	return func(ctx context.Context, args, env []string, log io.Writer) ([]byte, error) {
		t, err := (&keyless.Tokens{Getenv: o.getenv, Audience: "api://AzureADTokenExchange"}).Token(ctx)
		if err != nil {
			return nil, fmt.Errorf("ARM_USE_OIDC: %w", err)
		}
		return run(ctx, args, append(slices.Clip(env), "ARM_OIDC_TOKEN="+t), log)
	}
}

// runTofu runs the tofu on PATH that registers the clouds' images: in a session of its own, a cancelled run
// interrupted once (OpenTofu writes its state before it exits) and killed with what it started
// once the grace period has passed.
func runTofu(ctx context.Context, args, env []string, log io.Writer) ([]byte, error) {
	return install.ExecTool{Bin: "tofu", Grace: 5 * time.Minute}.Run(ctx, install.Cmd{Args: args, Env: env, Stream: log})
}
