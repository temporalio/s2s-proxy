package syswf

import "go.temporal.io/server/common/primitives"

// systemWorkflowNamespace is the server's own workflows in the namespace it keeps
// them in, such as its scanners. They are told by the ID every one of them has. A
// workflow there without it is an error, as nothing but the server's own belongs
// there. Nothing in these is user data, and no list of message types is kept for
// them, since they have many.
var systemWorkflowNamespace = &Policy{
	Name:      "system workflow namespace",
	Namespace: primitives.SystemNamespaceID,
	Prefix:    systemWorkflowPrefix,
}
