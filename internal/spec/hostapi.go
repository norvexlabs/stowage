package spec

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// The groups of the host daemon's app routes a service may be given (shapes.kairos.host_api):
// every read (status), the elements of the nftables sets (sets), the backups and their settings
// (backup), the network and the uplinks' mode (network), and what stops or replaces what runs
// (lifecycle). The daemon's routes name theirs.
const (
	HostStatus    = "status"
	HostSets      = "sets"
	HostBackup    = "backup"
	HostNetwork   = "network"
	HostLifecycle = "lifecycle"
)

// HostGroups are the groups, in the order messages give them.
var HostGroups = []string{HostStatus, HostSets, HostBackup, HostNetwork, HostLifecycle}

// HostAPI is shapes.kairos.host_api: the compose services given the host daemon's app socket,
// each a token of its own. A list gives each every group, those a later Stowage adds included; a
// mapping gives each the groups it names. In JSON, each form as it is written: a list is what an
// older reader of a release reads.
type HostAPI struct {
	Every  []string
	Groups map[string][]string
}

func (a *HostAPI) UnmarshalYAML(n *yaml.Node) error {
	*a = HostAPI{}
	switch n.Kind {
	case yaml.SequenceNode:
		return n.Decode(&a.Every)
	case yaml.MappingNode:
		return n.Decode(&a.Groups)
	}
	return fmt.Errorf("line %d: host_api: a list of services, or { <service>: [<group>, …] } (%s)", n.Line, strings.Join(HostGroups, ", "))
}

func (a HostAPI) MarshalJSON() ([]byte, error) {
	if a.Groups != nil {
		return json.Marshal(a.Groups)
	}
	return json.Marshal(a.Every)
}

func (a *HostAPI) UnmarshalJSON(raw []byte) error {
	*a = HostAPI{}
	if strings.HasPrefix(strings.TrimSpace(string(raw)), "{") {
		return json.Unmarshal(raw, &a.Groups)
	}
	return json.Unmarshal(raw, &a.Every)
}

// Services are the services named, sorted.
func (a HostAPI) Services() []string {
	out := append(slices.Clone(a.Every), slices.Collect(maps.Keys(a.Groups))...)
	slices.Sort(out)
	return slices.Compact(out)
}

// Allows reports whether service is given group's routes.
func (a HostAPI) Allows(service, group string) bool {
	return slices.Contains(a.Every, service) || slices.Contains(a.Groups[service], group)
}

// HostTokenVar is the variable of an install's .env holding service's token of the app socket.
func HostTokenVar(service string) string {
	return "STOWAGE_HOST_TOKEN_" + strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(service))
}
