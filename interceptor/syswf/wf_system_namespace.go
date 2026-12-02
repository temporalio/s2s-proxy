package syswf

import (
	"strings"

	"go.temporal.io/server/common/primitives"
)

// systemWorkflowNamespace is the server's own workflows in the namespace it keeps them
// in, such as its scanners. They are told by the ID every one of them has. A
// workflow there without it is an error, as nothing but the server's own belongs
// there. Nothing in these is user data, and no list of message types is kept for
// them, since they have many.
type systemWorkflowNamespace struct{}

func (systemWorkflowNamespace) Name() string { return "system workflow namespace" }

func (systemWorkflowNamespace) Match(info ExecutionInfo) bool {
	return info.NamespaceID == primitives.SystemNamespaceID && strings.HasPrefix(info.WorkflowID, systemWorkflowPrefix)
}

func (systemWorkflowNamespace) Payload(p Payload) error { return leaveAsIs(p) }
