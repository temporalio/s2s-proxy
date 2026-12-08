package config

import (
	"fmt"
	"strings"
)

// NamespaceExportModeOverrides maps a local namespace name to the export modes for
// the local and remote receivers. A nil mode removes the key from the snapshot.
type NamespaceExportModeOverrides map[string]map[string]*string

func (o NamespaceExportModeOverrides) validate() error {
	for name, modes := range o {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("local namespace name must be nonempty")
		}
		_, hasLocal := modes["local"]
		_, hasRemote := modes["remote"]
		if len(modes) != 2 || !hasLocal || !hasRemote {
			return fmt.Errorf("namespace %q must specify both local and remote modes; use null to omit the key", name)
		}
	}
	return nil
}

// ReceiverModes returns the namespace export modes for the local and remote receivers.
func (o NamespaceExportModeOverrides) ReceiverModes() (local, remote map[string]*string) {
	if len(o) == 0 {
		return nil, nil
	}
	local, remote = make(map[string]*string, len(o)), make(map[string]*string, len(o))
	for name, modes := range o {
		local[name], remote[name] = modes["local"], modes["remote"]
	}
	return local, remote
}
