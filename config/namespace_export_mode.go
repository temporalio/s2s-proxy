package config

import (
	"fmt"
	"strings"
)

// NamespaceExportModes holds the local and remote receivers' values. A nil
// value removes the key from that receiver's namespace snapshot.
type NamespaceExportModes map[string]*string

// NamespaceExportModeOverrides maps a local namespace name to receiver modes.
type NamespaceExportModeOverrides map[string]NamespaceExportModes

func (m NamespaceExportModes) validateDefault() error {
	if m == nil {
		return nil
	}
	return m.validate()
}

func (m NamespaceExportModes) validate() error {
	_, hasLocal := m["local"]
	_, hasRemote := m["remote"]
	if len(m) != 2 || !hasLocal || !hasRemote {
		return fmt.Errorf("must specify both local and remote modes; use null to omit the key")
	}
	return nil
}

func (o NamespaceExportModeOverrides) validate() error {
	for name, modes := range o {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("local namespace name must be nonempty")
		}
		if err := modes.validate(); err != nil {
			return fmt.Errorf("namespace %q: %w", name, err)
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
