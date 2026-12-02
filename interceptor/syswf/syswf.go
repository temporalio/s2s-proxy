// Package syswf says how the payloads of the workflows the server owns are
// sealed. Each known type has a policy in its own wf_*.go file, and For picks
// the one that claims an execution by its workflow ID.
//
// It fails closed. A workflow ID in the server's own ID space that no policy
// claims is an error, so nothing is sent for it. An ordinary execution has no
// policy and is sealed whole by the caller.
package syswf

import (
	"fmt"
	"strings"

	"go.temporal.io/api/common/v1"
	"go.temporal.io/server/common/primitives"
)

// systemWorkflowPrefix starts the workflow ID of everything the server owns.
const systemWorkflowPrefix = "temporal-sys-"

type (
	// Policy is how one known type of system workflow is sealed.
	Policy interface {
		// Name says which type this is, for errors.
		Name() string
		// Match reports whether the execution is of this type.
		Match(ExecutionInfo) bool
		// Payload seals or opens one payload of a matching execution, in place.
		Payload(Payload) error
	}

	// Payload is one payload of a matching execution.
	Payload struct {
		// Open is set when the payload is being opened rather than sealed.
		Open bool
		// Payload is changed in place.
		Payload *common.Payload
		// Visit seals or opens, as Open says, every payload in m.
		Visit func(m *common.Payloads) error
	}

	// ExecutionInfo is what is known about the execution a payload belongs to.
	ExecutionInfo struct {
		NamespaceID string
		WorkflowID  string
	}
)

// policies is every known type. Adding a type means adding a wf_*.go file and a
// line here.
var policies = []Policy{
	systemWorkflowNamespace{},
	scheduler{},
	workerDeployment{},
}

// For returns the policy for the execution described by info, or nil for an
// ordinary execution. A workflow ID in the server's own ID space that no policy
// claims is an error, and so is any workflow in the system namespace that none
// does.
func For(info ExecutionInfo) (Policy, error) {
	for _, p := range policies {
		if p.Match(info) {
			return p, nil
		}
	}

	if info.NamespaceID == primitives.SystemNamespaceID {
		return nil, fmt.Errorf("no encryption policy for workflow %q in the system namespace", info.WorkflowID)
	}

	if strings.HasPrefix(info.WorkflowID, systemWorkflowPrefix) {
		return nil, fmt.Errorf("no encryption policy for system workflow %q in namespace %q", info.WorkflowID, info.NamespaceID)
	}

	return nil, nil
}

// leaveAsIs is the Payload of a policy that seals nothing. Opening still opens,
// so a payload a peer sealed whole is not left sealed.
func leaveAsIs(p Payload) error {
	if !p.Open {
		return nil
	}

	return sealWhole(p)
}

// sealWhole is the Payload of a policy that seals every payload.
func sealWhole(p Payload) error {
	return p.Visit(&common.Payloads{Payloads: []*common.Payload{p.Payload}})
}
