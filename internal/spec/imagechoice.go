package spec

import (
	"fmt"
	"maps"
	"slices"

	"go.yaml.in/yaml/v3"
)

// ImageChoice is services.<name>.image: the key of images: an input chooses the service's image
// from, by its value ({ input: KEY, choices: { <value>: { image: <key>, gpu: <bool> } } }).
type ImageChoice struct {
	Input   string            `yaml:"input"`
	Choices map[string]Choice `yaml:"choices"`
}

// Choice is what one value of an image choice's input runs: the image (a key of images:) and
// whether the service asks for an NVIDIA GPU with it.
type Choice struct {
	Image string `yaml:"image"`
	GPU   bool   `yaml:"gpu"`
}

func (c *ImageChoice) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: an image an input chooses: { input: KEY, choices: { <value>: { image: <key>, gpu: <bool> } } }", n.Line)
	}
	if err := knownKeys(n, "an image an input chooses", "input", "choices"); err != nil {
		return err
	}
	var v struct {
		Input   string         `yaml:"input"`
		Choices map[string]any `yaml:"choices"`
	}
	if err := n.Decode(&v); err != nil {
		return err
	}
	if v.Input == "" || len(v.Choices) == 0 {
		return fmt.Errorf("line %d: an image an input chooses names its input and an image by each of its values (input, choices)", n.Line)
	}
	out := ImageChoice{Input: v.Input, Choices: map[string]Choice{}}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value != "choices" {
			continue
		}
		m := n.Content[i+1]
		for j := 0; j+1 < len(m.Content); j += 2 {
			val, node := m.Content[j].Value, m.Content[j+1]
			if node.Kind != yaml.MappingNode {
				return fmt.Errorf("line %d: choices.%s: { image: <key>, gpu: <bool> }", node.Line, val)
			}
			if err := knownKeys(node, "choices."+val, "image", "gpu"); err != nil {
				return err
			}
			var c Choice
			if err := node.Decode(&c); err != nil {
				return err
			}
			if c.Image == "" {
				return fmt.Errorf("line %d: choices.%s names no image (a key of images:)", node.Line, val)
			}
			out.Choices[val] = c
		}
	}
	*c = out
	return nil
}

// Set reports whether an input chooses the service's image.
func (c *ImageChoice) Set() bool { return c != nil && c.Input != "" }

// Values are the values of the choosing input, sorted.
func (c *ImageChoice) Values() []string { return slices.Sorted(maps.Keys(c.Choices)) }

// Images are the keys of images: the choices name, sorted, each once.
func (c *ImageChoice) Images() []string {
	var out []string
	for _, ch := range c.Choices {
		if !slices.Contains(out, ch.Image) {
			out = append(out, ch.Image)
		}
	}
	slices.Sort(out)
	return out
}

// GPU reports whether any choice asks for a GPU.
func (c *ImageChoice) GPU() bool {
	for _, ch := range c.Choices {
		if ch.GPU {
			return true
		}
	}
	return false
}

// Chosen is what the services whose image an input chooses run, by service, for the input values
// get returns; a value naming no choice is left out (the installer refuses it at its input).
func (s *Spec) Chosen(get func(string) string) map[string]Choice {
	out := map[string]Choice{}
	for _, name := range sortedKeys(s.Services) {
		c := s.Services[name].Image
		if !c.Set() {
			continue
		}
		if ch, ok := c.Choices[get(c.Input)]; ok {
			out[name] = ch
		}
	}
	return out
}

// HookImages are the keys of images: the hooks run or read (provision, backup, health, the schema
// compatibility check's command or the image whose label its sql provider reads), the
// handoffs' runs and checks and the secrets' finish checks, sorted, each once.
func (s *Spec) HookImages() []string {
	var out []string
	add := func(k string) {
		if k != "" && !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	compat := s.DB().SchemaCompat
	for _, p := range []*Provider{s.Hooks.Provision, s.Backup, &s.Health, &compat} {
		if p == nil {
			continue
		}
		// image: the container it runs; reads_newer_image (the sql schema check): the image whose
		// label a rollback inspects.
		for _, key := range []string{"image", "reads_newer_image"} {
			if k, ok := p.Config[key].(string); ok {
				add(k)
			}
		}
	}
	for _, h := range s.Handoffs {
		add(h.Run.Image)
		if h.Check != nil {
			add(h.Check.Image)
		}
	}
	for _, sec := range s.Secrets {
		if sec.FinishCheck != nil {
			add(sec.FinishCheck.Image)
		}
	}
	slices.Sort(out)
	return out
}
