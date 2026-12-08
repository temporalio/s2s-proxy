package config

import (
	"fmt"

	"go.temporal.io/server/common/primitives"
)

// NamespaceExportModeOverrides maps a namespace UUID to the export modes for
// the local and remote receivers. A nil mode removes the key from the snapshot.
type NamespaceExportModeOverrides map[string]map[string]*string

func (o NamespaceExportModeOverrides) validate() error {
	for id, modes := range o {
		uuid, err := primitives.ParseUUID(id)
		if err != nil || len(uuid) == 0 || uuid.String() != id {
			return fmt.Errorf("%q must be a canonical namespace UUID", id)
		}
		_, hasLocal := modes["local"]
		_, hasRemote := modes["remote"]
		if len(modes) != 2 || !hasLocal || !hasRemote {
			return fmt.Errorf("namespace %q must specify both local and remote modes; use null to omit the key", id)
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
	for id, modes := range o {
		local[id], remote[id] = modes["local"], modes["remote"]
	}
	return local, remote
}
