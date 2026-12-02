package syswf

import (
	"strings"

	"go.temporal.io/server/common/primitives"
)

// systemNamespace is the server's own workflows in the namespace it keeps them
// in, such as its scanners. They are told by the ID every one of them has. A
// workflow there without it is not exempt. Nothing in these is user data, and no
// list of message types is kept for them, since they have many.
type systemNamespace struct{}

func (systemNamespace) Name() string { return "system namespace" }

func (systemNamespace) Match(info ExecutionInfo) bool {
	return info.NamespaceID == primitives.SystemNamespaceID && strings.HasPrefix(info.WorkflowID, systemPrefix)
}

func (systemNamespace) Payload(p Payload) error { return leaveAsIs(p) }
