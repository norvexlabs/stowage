package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/publish"
	"github.com/norvexlabs/stowage/internal/ui"
	"github.com/norvexlabs/stowage/internal/version"
	"github.com/norvexlabs/stowage/internal/workflow"
)

func workflowCmd(o *options) *cobra.Command {
	var channel, since string
	var check bool
	c := &cobra.Command{
		Use:   "workflow",
		Short: "Write the GitHub Actions workflows that build, sign and publish the project's releases with no key",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			files, dir, spec, err := o.workflows(cmd, channel, since)
			if err != nil {
				return err
			}
			out := ui.New(o.out, false)
			names := slices.Sorted(maps.Keys(files))
			var stale, write []string
			for _, name := range names { // each checked before any is written
				path := filepath.Join(dir, name)
				had, err := os.ReadFile(path)
				switch {
				case errors.Is(err, os.ErrNotExist):
					write = append(write, name)
				case err != nil:
					return err
				case bytes.Equal(had, files[name]):
				default:
					if of, ok := workflow.WrittenFor(had); !ok {
						return fmt.Errorf("%s was not written by stowage workflow: move it away, or name another workflow in signing's cosign-keyless", path)
					} else if of != spec {
						return fmt.Errorf("%s is the workflow of %s, not of %s: name another workflow in signing's cosign-keyless, or delete the file if that project moved", path, of, spec)
					}
					write = append(write, name)
				}
			}
			for _, name := range names {
				path := filepath.Join(dir, name)
				if !slices.Contains(write, name) {
					fmt.Fprintln(o.out, out.OK(path+" is up to date"))
					continue
				}
				if check {
					stale = append(stale, path)
					continue
				}
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(path, files[name], 0o644); err != nil {
					return err
				}
				fmt.Fprintln(o.out, out.OK("wrote "+path))
			}
			if len(stale) > 0 {
				return fmt.Errorf("%s: not what %s and this stowage give: run stowage workflow again, with the flags its first line names", strings.Join(stale, ", "), spec)
			}
			return nil
		},
	}
	c.Flags().StringVar(&since, "since", "", "the day (YYYY-MM-DD) before which releases are listed, not verified, by the weekly workflow: those signed only by a key the project dropped")
	c.Flags().StringVar(&channel, "channel", "", "the channel a pushed tag publishes on (default: the one that moves latest, else the first)")
	c.Flags().BoolVar(&check, "check", false, "write nothing: fail when the files differ from what would be written")
	return c
}

// workflows are the project's workflows, the directory they go in and the spec's path in the
// repository.
func (o *options) workflows(cmd *cobra.Command, channel, since string) (workflow.Files, string, string, error) {
	args := ""
	for _, f := range []struct{ name, value string }{{"channel", channel}, {"since", since}} {
		if f.value != "" {
			args += " --" + f.name + " " + f.value
		}
	}
	p, v, err := o.releaseVersion()
	if err != nil {
		return nil, "", "", err
	}
	if err := (version.SemVer{}).Validate(o.buildVersion); err != nil {
		return nil, "", "", fmt.Errorf("this stowage is not a release (version %q): the jobs download the release that wrote the workflow", o.buildVersion)
	}
	if channel == "" {
		channel = defaultChannel(p.Spec.Channels, p.Spec.ChannelNames())
	}
	if _, ok := p.Spec.Channels[channel]; !ok {
		return nil, "", "", fmt.Errorf("channel %q is not declared (%s)", channel, strings.Join(p.Spec.ChannelNames(), ", "))
	}
	installers, err := o.installerSet()
	if err != nil {
		return nil, "", "", fmt.Errorf("this stowage's installers: %w", err)
	}
	pub := &publish.Publisher{Project: p, Installer: installers, StowageVersion: o.buildVersion}
	if err := pub.Unpinned(); err != nil {
		return nil, "", "", err
	}
	g, err := pub.Graph(v, 1, channel)
	if err != nil {
		return nil, "", "", err
	}
	root, err := filepath.Abs(p.Root)
	if err != nil {
		return nil, "", "", err
	}
	top, err := repositoryRoot(root)
	if err != nil {
		return nil, "", "", err
	}
	dir, err := filepath.Rel(top, root)
	if err != nil {
		return nil, "", "", err
	}
	file, err := filepath.Abs(o.specFile())
	if err != nil {
		return nil, "", "", err
	}
	if file, err = filepath.Rel(top, file); err != nil {
		return nil, "", "", err
	}
	spec := filepath.ToSlash(file)
	sum, err := o.releaseSHA256(cmd.Context())
	if err != nil {
		return nil, "", "", err
	}
	files, err := workflow.Generate(p.Spec, workflow.Options{Dir: filepath.ToSlash(dir), Spec: spec, Args: args, Since: since, Nodes: publish.SplitNodes(p, g), Channel: channel, Stowage: o.buildVersion, SHA256: sum})
	return files, filepath.Join(top, ".github", "workflows"), spec, err
}

// repositoryRoot is the git work tree dir is in: the nearest directory above holding .git.
func repositoryRoot(dir string) (string, error) {
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d, nil
		}
		if d == filepath.Dir(d) {
			return "", fmt.Errorf("%s is in no git repository: its workflows go in the repository's .github/workflows", dir)
		}
	}
}

// releaseAsset is Stowage's executable in its GitHub release, the one a job runs.
const releaseAsset = "stowage-linux-amd64"

// releaseSHA256 is the SHA-256 of this version's executable as its GitHub release gives it. It must be
// this one's: a workflow is written by the stowage its jobs run.
func (o *options) releaseSHA256(ctx context.Context) (string, error) {
	base := o.releases
	if base == "" {
		base = "https://github.com/norvexlabs/stowage/releases/download"
	}
	url := base + "/v" + o.buildVersion + "/SHA256SUMS"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	res, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		return "", fmt.Errorf("the checksums of stowage %s: %w", o.buildVersion, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: %s: the jobs download stowage %s from its GitHub release, and there is none", url, res.Status, o.buildVersion)
	}
	sums, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return "", fmt.Errorf("%s: %w", url, err)
	}
	own, err := o.ownSHA256()
	if err != nil {
		return "", err
	}
	for _, l := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[1] == releaseAsset {
			if f[0] != own {
				return "", fmt.Errorf("this stowage is not the %s of release %s, which the jobs run: run that one", releaseAsset, o.buildVersion)
			}
			return own, nil
		}
	}
	return "", fmt.Errorf("%s names no %s", url, releaseAsset)
}

// ownSHA256 is this executable's: the release's, which the jobs download and hold to it.
func (o *options) ownSHA256() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
