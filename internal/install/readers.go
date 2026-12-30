package install

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/norvexlabs/stowage/internal/command"
)

// ReaderLabel labels a reader: a one-off container that reads the stack, on its network, without
// the install's lifecycle lock — the `schema` verb's command, a health command, the front's image
// `secrets export` reads the local CA in. Its value is the Unix time the run is over by
// (readerUntil). A run that needs the stack's networks gone removes every reader (down); one past
// its time is what a killed run left, and any run removes it (sweepReaders).
const ReaderLabel = "io.stowage.reader"

// readerMargin is what a reader's run may take beside its own bound: its container's making and
// its removal.
const readerMargin = removeWait + time.Minute

// readerFileAge is the age of a reader's compose file no run uses any more: past the longest run
// (its wait for its image and its files included).
const readerFileAge = 2 * command.MaxTimeoutS * time.Second

// readerUntil is ReaderLabel's value for a run bounded by timeout, about to start.
func readerUntil(timeout time.Duration) string {
	return strconv.FormatInt(time.Now().Add(timeout+readerMargin).Unix(), 10)
}

// errReaderKilled is a reader whose container was killed under it.
var errReaderKilled = errors.New("its container was killed (exit 137): by a run that takes the stack down (a start that makes its networks again, reset-db, uninstall), else for want of memory: once no such run is under way, run this again")

// errReaderCut is a reader that failed while another run held the install's lifecycle lock, which may
// have taken the stack from under it.
var errReaderCut = errors.New("the read failed while a run that may take the stack down is under way: once it is done, run this again")

// readerKilled reports whether err is a run's whose container was killed (SIGKILL's status).
func readerKilled(err error) bool {
	var code interface{ ExitCode() int }
	return errors.As(err, &code) && code.ExitCode() == 137
}

// removeReaders removes the readers of the Compose project, running or not: every one, or with
// ended those past their time alone. One gone meanwhile is removed.
func (in *Installer) removeReaders(ctx context.Context, project string, ended bool) error {
	own, err := projectFilter(project)
	if err != nil {
		return err
	}
	out, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"ps", "--all", "--filter", own, "--filter", "label=" + ReaderLabel,
		"--format", `{{.ID}} {{.Label "` + ReaderLabel + `"}}`}})
	if err != nil {
		return fmt.Errorf("listing the containers reading the stack: %w", err)
	}
	var errs []error
	for line := range strings.Lines(string(out)) {
		id, until, _ := strings.Cut(strings.TrimSpace(line), " ")
		if id == "" {
			continue
		}
		if t, err := strconv.ParseInt(until, 10, 64); ended && (err != nil || time.Now().Unix() <= t) {
			continue
		}
		if _, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"rm", "--force", id}}); !containerGone(err) {
			errs = append(errs, fmt.Errorf("removing the container %s, which reads the stack: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// sweepReaders removes what killed readers left: their containers past their time, and their
// compose files. What cannot be removed is a warning: the next run tries again.
func (in *Installer) sweepReaders(ctx context.Context, env *EnvFile) {
	project, _ := env.Get(projectVar)
	if err := in.removeReaders(ctx, project, true); err != nil {
		in.O.logf("warning: what a run cut off may have left stays: %v", err)
	}
	for _, prefix := range []string{schemaRunPrefix, healthFilePrefix} {
		files, _ := filepath.Glob(in.path(prefix + "*.yaml"))
		for _, f := range files {
			if fi, err := os.Lstat(f); err != nil || time.Since(fi.ModTime()) <= readerFileAge {
				continue
			}
			if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
				in.O.logf("warning: what a run cut off left stays: %v", err)
			}
		}
	}
}

// downTries is how many times down stops the stack while a network that must go stays: a reader may
// start between the readers' removal and the network's.
const downTries = 3

// down is `docker compose down` with args on the stack environ configures. Compose leaves a network
// a container still uses, and exits 0: the readers are removed first (each can be run again, and
// this run never waits for one), and a network that stays with a container on it is said, naming
// both: an error when must, the names of the networks what follows needs gone, lists it, else a warning. One that stays with no container (an earlier release's) changes nothing.
// args never delete a volume (--volumes): that is its caller's, once down returned nil.
func (in *Installer) down(ctx context.Context, environ, must []string, args ...string) error {
	project := environLookup(environ)(projectVar)
	for try := 1; ; try++ {
		if err := in.removeReaders(ctx, project, false); err != nil {
			return err
		}
		if _, err := in.O.Docker.Run(ctx, Cmd{Args: append(append(in.composeBase(), "down", "--remove-orphans"), args...), Env: environ, Stream: in.O.Log}); err != nil {
			return err
		}
		left, err := in.networksLeft(ctx, project)
		if err != nil {
			if len(must) > 0 {
				return err
			}
			in.O.logf("warning: %v", err)
			return nil
		}
		again := false
		var kept, held []string // what holds the networks that must go, and the others
		for _, n := range left {
			needed := slices.Contains(must, n.name)
			again = again || needed
			switch {
			case n.by == "":
			case needed:
				kept = append(kept, n.String())
			default:
				held = append(held, n.String())
			}
		}
		if again && try < downTries {
			continue
		}
		if len(kept) > 0 {
			return fmt.Errorf("the stack is stopped, but not its networks removed: %s: disconnect each container (`docker network disconnect --force NETWORK CONTAINER`) or remove it, then run again", strings.Join(kept, "; "))
		}
		for _, h := range held {
			in.O.logf("warning: %s: the network stays as it is", h)
		}
		return nil
	}
}

// networkInUse is what the engine says of a network it does not remove for a container on it.
const networkInUse = "has active endpoints"

// onNetworks runs c, a compose command that makes the stack's changed networks again before it runs
// its containers. A start removes the readers before its first (startFirst); one that came on a
// network meanwhile fails the command, the network's containers stopped: the readers are removed
// and c runs once more. Any other failure is c's.
func (in *Installer) onNetworks(ctx context.Context, c Cmd) ([]byte, error) {
	var stdin []byte
	if c.Stdin != nil {
		var err error
		if stdin, err = io.ReadAll(c.Stdin); err != nil {
			return nil, err
		}
	}
	run := func() ([]byte, bool, error) {
		r := c
		if c.Stdin != nil {
			r.Stdin = bytes.NewReader(stdin)
		}
		var said tailBuffer // a streamed command's error carries none of what it said
		if c.Stream != nil {
			r.Stream = io.MultiWriter(c.Stream, &said)
		}
		out, err := in.O.Docker.Run(ctx, r)
		return out, err != nil && (strings.Contains(err.Error(), networkInUse) || bytes.Contains(said.Bytes(), []byte(networkInUse))), err
	}
	out, inUse, err := run()
	if !inUse || ctx.Err() != nil {
		return out, err
	}
	in.O.logf("a network of the stack was in use as it was made again: removing the containers reading the stack, then once more")
	if rerr := in.removeReaders(ctx, environLookup(c.Env)(projectVar), false); rerr != nil {
		return out, errors.Join(err, rerr)
	}
	out, _, err = run()
	return out, err
}

// networkLeft is a network of the stack a down left: its name, and the containers on it, none for "".
type networkLeft struct{ name, by string }

func (n networkLeft) String() string { return n.name + " is held by " + n.by }

// networksLeft lists the networks of the Compose project that are still there.
func (in *Installer) networksLeft(ctx context.Context, project string) ([]networkLeft, error) {
	own, err := projectFilter(project)
	if err != nil {
		return nil, err
	}
	out, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"network", "ls", "--quiet", "--filter", own}})
	if err != nil {
		return nil, fmt.Errorf("the stack is stopped, but listing its networks: %w", err)
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil, nil
	}
	out, err = in.O.Docker.Run(ctx, Cmd{Args: append([]string{"network", "inspect", "--format", `{{.Name}}{{range $id, $c := .Containers}} {{or $c.Name $id}}{{end}}`}, ids...)})
	if err != nil {
		return nil, fmt.Errorf("the stack is stopped, but reading the networks it left: %w", err)
	}
	var left []networkLeft
	for line := range strings.Lines(string(out)) {
		if f := strings.Fields(line); len(f) > 0 {
			left = append(left, networkLeft{f[0], strings.Join(f[1:], ", ")})
		}
	}
	return left, nil
}
