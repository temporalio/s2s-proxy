// Package syswf says how the payloads of the workflows the server owns are
// sealed. Each known type has a policy in its own file. A workflow ID in the
// `temporal-sys-` ID space that has no policy is an error, so a type this
// package does not know fails closed and nothing is sent.
package syswf

import (
	"fmt"
	"strings"

	"go.temporal.io/server/common/primitives"
)

// idPrefix starts the ID of every workflow the server owns.
const idPrefix = "temporal-sys-"

// Action is what to do with the payloads of an execution.
type Action int

const (
	// SealWhole seals every payload, as for any user payload.
	SealWhole Action = iota
	// Skip leaves every payload as it is.
	Skip
)

// ExecutionInfo is what is known about the execution a payload belongs to.
type ExecutionInfo struct {
	NamespaceID string
	WorkflowID  string
}

// Policy is how one known type of system workflow is sealed.
type Policy interface {
	Match(ExecutionInfo) bool
	Action() Action
}

// policies is every known type. Adding a type means adding a file and a line
// here.
var policies = []Policy{
	scheduler{},
	workerDeployment{},
}

// For returns the action for the execution described by info. A workflow ID
// in the server's own ID space that no policy claims is an error.
func For(info ExecutionInfo) (Action, error) {
	if info.NamespaceID == primitives.SystemNamespaceID {
		return Skip, nil
	}

	for _, p := range policies {
		if p.Match(info) {
			return p.Action(), nil
		}
	}

	if strings.HasPrefix(info.WorkflowID, idPrefix) {
		return SealWhole, fmt.Errorf("no encryption policy for system workflow %q", info.WorkflowID)
	}

	return SealWhole, nil
}
