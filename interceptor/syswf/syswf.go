// Package syswf says how the payloads of the workflows the server owns are
// sealed. Each known type is a Policy declared in its own wf_*.go file, and For
// picks the one that claims an execution by its workflow ID. See README.md.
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
	"google.golang.org/protobuf/proto"
)

// systemWorkflowPrefix starts the workflow ID of everything the server owns.
const systemWorkflowPrefix = "temporal-sys-"

type (
	// Policy is how one known type of system workflow is sealed. Each is a
	// declaration in its own wf_*.go file.
	Policy struct {
		// Name labels the policy in errors, logs and metrics.
		Name string
		// Namespace limits the policy to one namespace ID. Empty is any.
		Namespace string
		// Prefix is the start of the workflow IDs the policy claims. It must not
		// be empty.
		Prefix string
		// Messages is every message type the workflow's payloads may hold. A
		// payload naming another is an error. Nil leaves every payload as it is.
		Messages messages
		// UserMemo says the workflow's memo holds user data: every entry is
		// sealed whole, except those named in ServerMemo, which are handled like
		// any other payload of the workflow. Off, the memo is handled like any
		// other payload.
		UserMemo bool
		// ServerMemo is the memo entries the server reads, which stay readable
		// when UserMemo is set.
		ServerMemo map[string]bool
	}

	// Payload is one payload of a matching execution.
	Payload struct {
		// Open is set when the payload is being opened rather than sealed.
		Open bool
		// Payload is changed in place.
		Payload *common.Payload
		// Memo is set when the payload is a memo entry, and MemoKey names it.
		Memo    bool
		MemoKey string
		// Visit seals or opens, as Open says, every payload in m, a public API
		// message such as Payloads, a schedule action, or a failure.
		Visit func(m proto.Message) error
	}

	// ExecutionInfo is what is known about the execution a payload belongs to.
	ExecutionInfo struct {
		NamespaceID string
		WorkflowID  string
	}
)

// policies is every known type. Adding a type means adding a wf_*.go file and a
// line here. A workflow is claimed by the first policy that matches.
var policies = []*Policy{
	systemWorkflowNamespace,
	scheduler,
	workerDeployment,
}

// For returns the policy for the execution described by info, or nil for an
// ordinary execution. A workflow ID in the server's own ID space that no policy
// claims is an error, and so is any workflow in the system namespace that none
// does.
func For(info ExecutionInfo) (*Policy, error) {
	for _, p := range policies {
		if p.matches(info) {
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

func (p *Policy) matches(info ExecutionInfo) bool {
	return (p.Namespace == "" || p.Namespace == info.NamespaceID) && strings.HasPrefix(info.WorkflowID, p.Prefix)
}

// Payload seals or opens one payload of a workflow the policy claims. See
// [messages.payload].
func (p *Policy) Payload(payload Payload) error {
	if payload.Memo && p.UserMemo && !p.ServerMemo[payload.MemoKey] {
		return visitWhole(payload)
	}

	if p.Messages == nil {
		return leaveAsIs(payload)
	}

	return p.Messages.payload(payload)
}

// leaveAsIs is the Payload of a policy that seals nothing. Opening still opens,
// so a payload a peer sealed whole is not left sealed.
func leaveAsIs(p Payload) error {
	if !p.Open {
		return nil
	}

	return visitWhole(p)
}

// visitWhole seals or opens p's payload whole, in place. A visitor hands back
// new payloads rather than changing the ones it is given, so the result is
// copied over the payload.
func visitWhole(p Payload) error {
	ps := &common.Payloads{Payloads: []*common.Payload{p.Payload}}
	if err := p.Visit(ps); err != nil {
		return err
	}

	if out := ps.GetPayloads()[0]; out != p.Payload {
		proto.Reset(p.Payload)
		proto.Merge(p.Payload, out)
	}

	return nil
}
