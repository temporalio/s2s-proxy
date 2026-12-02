// Package syswf says how the payloads of the workflows the server owns are
// sealed. Each known type has a policy in its own wf_*.go file, and For picks
// the one that claims an execution.
//
// It fails closed. An execution that looks like the server's own, by its
// workflow ID or by the type it started as, but that no policy claims is an
// error, so nothing is sent for it. An ordinary execution has no policy and is
// sealed whole by the caller.
package syswf

import (
	"fmt"
	"slices"
	"strings"

	"go.temporal.io/api/common/v1"
	"go.temporal.io/server/common/primitives"
)

// systemPrefix starts the workflow IDs, and the workflow types, of everything
// the server owns.
const systemPrefix = "temporal-sys-"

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
		RunID       string
		// Start is how the run started, when its first event has been seen.
		Start *Start
	}

	// Start is what identifies a run, read from its first history event.
	Start struct {
		WorkflowType string
		TaskQueue    string
		Division     string
	}

	// kind is a workflow type and the namespace division its runs carry.
	kind struct{ workflowType, division string }
)

// policies is every known type. Adding a type means adding a wf_*.go file and a
// line here.
var policies = []Policy{
	systemNamespace{},
	scheduler{},
	workerDeployment{},
	batch{},
}

// For returns the policy for the execution described by info, or nil for an
// ordinary execution. An execution that looks like the server's own and that no
// policy claims is an error.
func For(info ExecutionInfo) (Policy, error) {
	for _, p := range policies {
		if p.Match(info) {
			return p, nil
		}
	}

	if strings.HasPrefix(info.WorkflowID, systemPrefix) {
		return nil, fmt.Errorf("no encryption policy for system workflow %q", info.WorkflowID)
	}

	if info.Start != nil && strings.HasPrefix(info.Start.WorkflowType, systemPrefix) {
		return nil, fmt.Errorf("no encryption policy for system workflow type %q", info.Start.WorkflowType)
	}

	return nil, nil
}

// matchesRun reports whether info is a run of one of kinds, by its workflow ID
// when idPrefix is set and by how it started when that is known. The server's
// own workflows are on the per-namespace worker task queue.
func matchesRun(info ExecutionInfo, idPrefix string, kinds ...kind) bool {
	if idPrefix != "" && !strings.HasPrefix(info.WorkflowID, idPrefix) {
		return false
	}

	if info.Start == nil {
		return idPrefix != ""
	}

	return info.Start.TaskQueue == primitives.PerNSWorkerTaskQueue &&
		slices.Contains(kinds, kind{info.Start.WorkflowType, info.Start.Division})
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
