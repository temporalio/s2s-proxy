// Package syswf says how the payloads of the workflows the server owns are
// sealed. Each known type has a policy in its own file. A workflow in the
// server's own ID space that no policy claims is an error, so a type this
// package does not know fails closed and nothing is sent.
package syswf

import (
	"fmt"
	"slices"
	"strings"

	"go.temporal.io/api/common/v1"
	"go.temporal.io/server/common/primitives"
	"google.golang.org/protobuf/proto"
)

// idPrefix starts the ID of every workflow the server owns.
const idPrefix = "temporal-sys-"

type (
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

	// Payload is one payload to seal or open, and everything a policy needs to
	// do it.
	Payload struct {
		// Open is set when the payload is being opened rather than sealed.
		Open bool
		// Parent is the message holding the payload, when it is a public API
		// message.
		Parent proto.Message
		// Payload is changed in place.
		Payload *common.Payload
		// Visit seals or opens, as Open says, every payload in m, an API message.
		Visit func(m proto.Message) error
	}

	// Policy is how one known type of system workflow is sealed.
	Policy interface {
		// Match reports whether the execution is of this type. It reads the start
		// when it is known, and otherwise falls back to the workflow ID.
		Match(ExecutionInfo) bool
		// Payload seals or opens one payload of a matching execution.
		Payload(Payload) error
	}
)

// policies is every known type. Adding a type means adding a file and a line
// here.
var policies = []Policy{
	scheduler{},
	workerDeployment{},
}

// For returns the policy for the execution described by info, or nil when it
// is an ordinary one, which is sealed whole. A workflow ID in the server's own
// ID space that no policy claims is an error.
func For(info ExecutionInfo) (Policy, error) {
	if info.NamespaceID == primitives.SystemNamespaceID {
		return skip{}, nil
	}

	for _, p := range policies {
		if p.Match(info) {
			return p, nil
		}
	}

	if strings.HasPrefix(info.WorkflowID, idPrefix) {
		return nil, fmt.Errorf("no encryption policy for system workflow %q", info.WorkflowID)
	}

	return nil, nil
}

// kind is a workflow type and the namespace division its runs carry.
type kind struct{ workflowType, division string }

// matches reports whether info is an execution with a workflow ID starting with
// idPrefix and, when its start is known, of one of kinds on the per-namespace
// worker task queue.
func matches(info ExecutionInfo, idPrefix string, kinds ...kind) bool {
	if !strings.HasPrefix(info.WorkflowID, idPrefix) {
		return false
	}

	if info.Start == nil {
		return true
	}

	if info.Start.TaskQueue != primitives.PerNSWorkerTaskQueue {
		return false
	}

	return slices.Contains(kinds, kind{info.Start.WorkflowType, info.Start.Division})
}

// skip leaves payloads as they are when sealing, and opens them when opening,
// so a payload sealed by a peer that does not know this type still opens.
type skip struct{}

func (skip) Match(ExecutionInfo) bool { return true }

func (skip) Payload(p Payload) error {
	if !p.Open {
		return nil
	}

	return p.Visit(&common.Payloads{Payloads: []*common.Payload{p.Payload}})
}
