package syswf

import "go.temporal.io/server/common/primitives"

// systemNamespace is everything in the namespace the server keeps its own
// workflows in. Nothing in it is user data.
type systemNamespace struct{}

func (systemNamespace) Name() string { return "system namespace" }

func (systemNamespace) Match(info ExecutionInfo) bool {
	return info.NamespaceID == primitives.SystemNamespaceID
}

func (systemNamespace) Payload(p Payload) error { return leaveAsIs(p) }
