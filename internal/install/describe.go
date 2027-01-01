package install

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/spec"
)

// MachineFormat is the version of the installer's machine interface, the JSON programs read
// (`describe --json`, `status --json`, the verbs' results). It moves only on a breaking change: a field removed, renamed or given
// another meaning. A field added keeps it.
const MachineFormat = 2

// firstInstallOnly are the settings an install records at its first run, by the names `describe`
// gives them, and how a run's options give each: a re-run given one is refused (rerun).
var firstInstallOnly = []firstInstallSetting{
	{"address", func(o *Options) bool { return o.Address != "" }},
	{"registry", func(o *Options) bool { return o.Registry != "" }},
	{"registry_ca", func(o *Options) bool { return o.RegistryCA != "" }},
	{"channel", func(o *Options) bool { return o.Channel != "" }},
}

// firstInstallSetting is a setting only a first install takes: its name, and whether a run's
// options give it.
type firstInstallSetting struct {
	Name  string
	given func(*Options) bool
}

// flag is the installer's flag giving the setting: its name, '_' read as '-'.
func (s firstInstallSetting) flag() string { return "--" + strings.ReplaceAll(s.Name, "_", "-") }

// firstInstallOnlyRefusal is a re-run's refusal of the settings it was given (at least one), each
// named by its flag.
func firstInstallOnlyRefusal(settings []firstInstallSetting) error {
	flags := make([]string, len(settings))
	for i, s := range settings {
		flags[i] = s.flag()
	}
	var named, verb string
	switch n := len(flags); n {
	case 1:
		named, verb = flags[0], "is"
	default:
		named, verb = strings.Join(flags[:n-1], ", ")+" and "+flags[n-1], "are"
	}
	return refuse("leave out "+named, "%s %s recorded at the first install: this directory already holds one (a re-run changes the inputs with --set, --answers and --domains, the front's ports, and its TLS mode and certificate)", named, verb)
}

// Description is `describe --json`: what the release this installer carries offers, read with no
// install. It comes from the payload's manifest and spec alone.
type Description struct {
	Format int    `json:"format"`
	Name   string `json:"name"`
	// ShortName is the <short> of the installer <short>-stow, which an install keeps as <dir>/<short>-stow.
	ShortName string           `json:"short_name"`
	Release   Version          `json:"release"`
	Channel   string           `json:"channel"`
	Shapes    []string         `json:"shapes"`
	Inputs    []DescribedInput `json:"inputs"`
	// TLSInputs are the inputs Stowage adds to the project's in a TLS mode of the front ([]
	// without a front), each with the modes that ask for it.
	TLSInputs        []DescribedTLSInput `json:"tls_inputs"`
	FirstInstallOnly []string            `json:"first_install_only"`
	// Registry is the prefix the release's images are pulled from when no --registry or
	// --image-registry gives a mirror.
	Registry string `json:"registry"`
	// StowageVersion is the Stowage release that built this installer, as its manifest records it
	// (empty when it records none).
	StowageVersion string `json:"stowage_version"`
	// Capabilities are this Stowage's names that hold for the release and this installer
	// (capabilities), sorted.
	Capabilities []string `json:"capabilities"`
	// Routes are the front's routes, in the spec's order ([] without a front): the names --ports
	// takes. L4Routes are the host ports published beside the front ([] when none).
	Routes   []DescribedRoute   `json:"routes"`
	L4Routes []DescribedL4Route `json:"l4_routes"`
	// Handoffs are the kits this release issues (`kit create`), in the spec's order ([] when none).
	Handoffs []DescribedHandoff `json:"handoffs"`
	// Secrets are the secrets the release generates, in the spec's order ([] when none): never a value.
	Secrets []DescribedSecret `json:"secrets"`
}

// DescribedSecret is a secret the release generates: for each shape the release declares, how
// `secrets rotate` changes it there (rotateWay: RotatePasses, RotateReplace or RotateNone) and
// whether `secrets set` takes a chosen value there (settableOn); whether a service reads it
// from a file; and whether the release's own check must agree before --finish (finish_check).
type DescribedSecret struct {
	Key      string            `json:"key"`
	Rotate   map[string]string `json:"rotate"`
	Settable map[string]bool   `json:"settable"`
	AsFile   bool              `json:"as_file"`
	// FinishCheck: `--finish` is refused, exit 3, while the release still needs the previous value.
	FinishCheck bool `json:"finish_check"`
}

// DescribedRoute is a front route: its name, and the host port it binds in loopback mode when
// --ports gives none (front.loopback_ports; 0, left out, when the spec gives none).
type DescribedRoute struct {
	Name         string `json:"name"`
	LoopbackPort int    `json:"loopback_port,omitempty"`
}

// DescribedL4Route is an L4 route: its name, protocol (tcp, udp) and host port, which no flag
// moves.
type DescribedL4Route struct {
	Name     string `json:"name"`
	Protocol string `json:"protocol"`
	Port     int    `json:"port"`
}

// DescribedHandoff is a handoff `kit create` issues: the project whose install takes its kit (For),
// the question naming the instance ("" when the handoff's name is the default), what it asks,
// the keys its kit gives, and whether `kit check` can prove one taken.
type DescribedHandoff struct {
	Name     string                `json:"name"`
	For      string                `json:"for"`
	Instance string                `json:"instance"`
	Ask      []DescribedHandoffAsk `json:"ask"`
	Gives    []string              `json:"gives"`
	Check    bool                  `json:"check"`
}

// DescribedHandoffAsk is a question of a handoff: a secret answer is given in a --json request or
// an --answers file, never by --set.
type DescribedHandoffAsk struct {
	Key    string `json:"key"`
	Prompt string `json:"prompt"`
	Secret bool   `json:"secret"`
}

// DescribedInput is one of the spec's inputs, in the spec's order. Default is left out for a
// secret input, whatever the spec holds; an empty Shapes is every shape.
type DescribedInput struct {
	Key      string   `json:"key"`
	Type     string   `json:"type"`
	Secret   bool     `json:"secret"`
	Required bool     `json:"required"`
	Optional bool     `json:"optional"`
	Shapes   []string `json:"shapes"`
	When     string   `json:"when"`
	Advanced bool     `json:"advanced"`
	// AsFile: a secret input a service reads from the file ${STOWAGE_SECRET_FILE_<KEY>} mounts.
	AsFile  bool    `json:"as_file"`
	Profile string  `json:"profile"`
	Prompt  string  `json:"prompt"`
	Default *string `json:"default,omitempty"`
}

// DescribedTLSInput is an input a TLS mode adds: an input's fields, and the modes (--tls) that ask
// for it.
type DescribedTLSInput struct {
	DescribedInput
	TLSModes []string `json:"tls_modes"`
}

// Describe is what r offers.
func Describe(r *Release) Description {
	d := Description{
		Format:         MachineFormat,
		Name:           r.Manifest.Name,
		ShortName:      r.Spec.Short(),
		Release:        Version{Version: r.Manifest.ProjectVersion, Revision: r.Manifest.Revision},
		Channel:        r.Manifest.Channel,
		Shapes:         append([]string{}, r.Spec.Shapes.Names()...),
		Inputs:         []DescribedInput{},
		Registry:       r.Spec.Registry.Prefix,
		StowageVersion: r.Manifest.StowageVersion,
		Capabilities:   capabilities(r),
		Routes:         []DescribedRoute{},
		L4Routes:       []DescribedL4Route{},
		Handoffs:       []DescribedHandoff{},
		Secrets:        []DescribedSecret{},
	}
	for _, sec := range r.Spec.Secrets {
		ds := DescribedSecret{Key: sec.Key, Rotate: map[string]string{}, Settable: map[string]bool{}, AsFile: sec.AsFile, FinishCheck: sec.FinishCheck != nil}
		for _, shape := range d.Shapes {
			ds.Rotate[shape], ds.Settable[shape] = rotateWay(sec, shape), settableOn(sec, shape)
		}
		d.Secrets = append(d.Secrets, ds)
	}
	for _, h := range r.Spec.Handoffs {
		dh := DescribedHandoff{Name: h.Name, For: h.For, Instance: h.Instance, Ask: []DescribedHandoffAsk{},
			Gives: append([]string{}, h.Gives...), Check: h.Check != nil}
		for _, a := range h.Ask {
			dh.Ask = append(dh.Ask, DescribedHandoffAsk{Key: a.Key, Prompt: a.Prompt, Secret: a.Secret})
		}
		d.Handoffs = append(d.Handoffs, dh)
	}
	for _, rt := range r.Spec.Front.Routes {
		d.Routes = append(d.Routes, DescribedRoute{Name: rt.Name, LoopbackPort: r.Spec.Front.LoopbackPorts[rt.Name]})
	}
	for _, rt := range r.Spec.L4.Routes {
		d.L4Routes = append(d.L4Routes, DescribedL4Route{Name: rt.Name, Protocol: rt.Protocol, Port: rt.Port})
	}
	for _, i := range r.Spec.Inputs {
		d.Inputs = append(d.Inputs, describeInput(i))
	}
	d.TLSInputs = describeTLSInputs(r.Spec)
	for _, s := range firstInstallOnly {
		d.FirstInstallOnly = append(d.FirstInstallOnly, s.Name)
	}
	return d
}

func describeInput(i spec.Input) DescribedInput {
	t := i.Type
	if t == "" {
		t = "text"
	}
	di := DescribedInput{Key: i.Key, Type: t, Secret: i.Secret, Required: i.Required, Optional: i.Optional,
		Shapes: append([]string{}, i.Shapes...), When: i.When, Advanced: i.Advanced, AsFile: i.Secret && i.AsFile, Profile: i.Profile, Prompt: i.Prompt}
	if !i.Secret {
		def := i.Default
		di.Default = &def
	}
	return di
}

// describeTLSInputs lists the tlsModeInputs a mode the release's front offers asks for, each with
// those modes, on the shapes the front serves (on Kubernetes the chart's ingress owns the
// certificate): none without a front, or with Kubernetes alone.
func describeTLSInputs(s *spec.Spec) []DescribedTLSInput {
	out := []DescribedTLSInput{}
	if !s.HasFront() {
		return out
	}
	// The shapes whose install runs the front: Docker, and the VM's (its Docker install).
	var shapes []string
	if s.Shapes.Docker != nil {
		shapes = append(shapes, "docker")
	}
	if s.Shapes.Kairos != nil {
		shapes = append(shapes, "kairos")
	}
	if len(shapes) == 0 {
		return out // Kubernetes alone: the chart's ingress owns the certificate
	}
	for _, t := range tlsModeInputs {
		var modes []string
		for _, m := range t.modes {
			if slices.Contains(s.Front.TLSModes, m) {
				modes = append(modes, m)
			}
		}
		if len(modes) == 0 {
			continue // no mode the release offers asks for it
		}
		i := t.Input
		i.Shapes = shapes
		out = append(out, DescribedTLSInput{describeInput(i), modes})
	}
	return out
}

// describeCommand is `describe`: Describe as JSON with --json, else a short summary for people.
func describeCommand(r *Release, stdout io.Writer) *cobra.Command {
	var asJSON bool
	c := &cobra.Command{
		Use:   "describe",
		Short: "What the release this installer carries offers: its shapes, its inputs, the settings only a first install takes",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			d := Describe(r)
			if asJSON {
				return printJSON(stdout, d)
			}
			return d.print(stdout)
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "print it as JSON, the machine interface")
	return c
}

func (d Description) print(w io.Writer) error {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s, channel %s\n", d.Name, d.Release, d.Channel)
	fmt.Fprintf(&b, "shapes    %s\n", strings.Join(d.Shapes, ", "))
	inputs := slices.Clone(d.Inputs)
	modes := map[string][]string{}
	for _, t := range d.TLSInputs {
		inputs = append(inputs, t.DescribedInput)
		modes[t.Key] = t.TLSModes
	}
	for _, i := range inputs {
		var tags []string
		if i.Type != "text" {
			tags = append(tags, i.Type)
		}
		for _, t := range []struct {
			on   bool
			name string
		}{{i.Secret, "secret"}, {i.Required, "required"}, {i.Optional, "optional"}, {i.Advanced, "advanced"}, {i.AsFile, "as file"}} {
			if t.on {
				tags = append(tags, t.name)
			}
		}
		if len(i.Shapes) > 0 {
			tags = append(tags, "shapes "+strings.Join(i.Shapes, ","))
		}
		if i.When != "" {
			tags = append(tags, "when "+i.When)
		}
		if m := modes[i.Key]; m != nil {
			tags = append(tags, "tls "+strings.Join(m, ","))
		}
		if i.Profile != "" {
			tags = append(tags, "profile "+i.Profile)
		}
		if i.Default != nil && *i.Default != "" {
			tags = append(tags, fmt.Sprintf("default %q", *i.Default))
		}
		fmt.Fprintf(&b, "input     %s", i.Key)
		if len(tags) > 0 {
			fmt.Fprintf(&b, " (%s)", strings.Join(tags, ", "))
		}
		b.WriteString("\n")
	}
	for _, rt := range d.Routes {
		fmt.Fprintf(&b, "route     %s", rt.Name)
		if rt.LoopbackPort != 0 {
			fmt.Fprintf(&b, " (loopback port %d)", rt.LoopbackPort)
		}
		b.WriteString("\n")
	}
	for _, rt := range d.L4Routes {
		fmt.Fprintf(&b, "l4 route  %s (%s/%d)\n", rt.Name, rt.Protocol, rt.Port)
	}
	for _, h := range d.Handoffs {
		check := ""
		if h.Check {
			check = ", checked"
		}
		fmt.Fprintf(&b, "handoff   %s (for %s, gives %s%s)\n", h.Name, h.For, strings.Join(h.Gives, ","), check)
	}
	for _, sec := range d.Secrets {
		var ways, settable []string
		for _, shape := range d.Shapes {
			ways = append(ways, shape+"="+sec.Rotate[shape])
			if sec.Settable[shape] {
				settable = append(settable, shape)
			}
		}
		tags := []string{"rotate " + strings.Join(ways, " ")}
		if len(settable) > 0 {
			tags = append(tags, "settable "+strings.Join(settable, ","))
		}
		if sec.AsFile {
			tags = append(tags, "as file")
		}
		if sec.FinishCheck {
			tags = append(tags, "finish checked")
		}
		fmt.Fprintf(&b, "secret    %s (%s)\n", sec.Key, strings.Join(tags, ", "))
	}
	fmt.Fprintf(&b, "registry  %s\n", d.Registry)
	if d.StowageVersion != "" {
		fmt.Fprintf(&b, "stowage   %s\n", d.StowageVersion)
	}
	fmt.Fprintf(&b, "first install only: %s\n", strings.Join(d.FirstInstallOnly, ", "))
	_, err := io.WriteString(w, b.String())
	return err
}

// versionLine is what `<short>-stow --version` prints after "<short>-stow version ": the release
// it carries and the Stowage release that built it.
func (r *Release) versionLine() string {
	v := fmt.Sprintf("%s (revision %d)", r.Manifest.ProjectVersion, r.Manifest.Revision)
	if r.Manifest.StowageVersion != "" {
		v += ", stowage " + r.Manifest.StowageVersion
	}
	return v
}
