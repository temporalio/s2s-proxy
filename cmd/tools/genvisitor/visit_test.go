package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

const syncActivityDetails = "temporal.server.api.replication.v1.SyncActivityTaskAttributes.details"

func messageDescriptor(t *testing.T, name protoreflect.FullName) protoreflect.MessageDescriptor {
	t.Helper()
	mt, err := protoregistry.GlobalTypes.FindMessageByName(name)
	require.NoError(t, err)
	return mt.Descriptor()
}

// pathsSeen records the path of every node the walk offers.
func pathsSeen(t *testing.T, root protoreflect.FullName, act func(VisitType) Action) []string {
	t.Helper()
	var seen []string
	Visit(messageDescriptor(t, root), func(vt VisitType, path VisitPath) Action {
		seen = append(seen, path.String())
		return act(vt)
	})
	return seen
}

func anyWithPrefix(paths []string, prefix string) bool {
	return slices.ContainsFunc(paths, func(p string) bool { return strings.HasPrefix(p, prefix) })
}

func TestVisitDescends(t *testing.T) {
	seen := pathsSeen(t, "temporal.server.api.replication.v1.SyncActivityTaskAttributes", func(VisitType) Action { return Descend })
	require.True(t, anyWithPrefix(seen, "SyncActivityTaskAttributes/Details/"), "details' children are visited")
}

func TestVisitAbortSkipsLaterSiblings(t *testing.T) {
	seen := pathsSeen(t, "temporal.server.api.replication.v1.SyncActivityTaskAttributes", func(vt VisitType) Action {
		if vt.FullName() == syncActivityDetails {
			return Abort
		}
		return Descend
	})

	require.Contains(t, seen, "SyncActivityTaskAttributes/Details")
	require.False(t, anyWithPrefix(seen, "SyncActivityTaskAttributes/LastFailure"), "Abort keeps the old stop-the-message behavior")
}

// A message already on the path is not entered again, so a recursive type
// does not recurse forever.
func TestVisitStopsAtCycles(t *testing.T) {
	seen := pathsSeen(t, "temporal.server.api.persistence.v1.StateMachineNode", func(VisitType) Action { return Descend })

	const recursive = "StateMachineNode/Children/StateMachineMap/MachinesById"
	require.Contains(t, seen, recursive, "control: the recursive field is offered")
	require.False(t, anyWithPrefix(seen, recursive+"/"), "the node type is not entered a second time")
}

func TestGoIdent(t *testing.T) {
	require.Equal(t, "ChasmNodeMetadata",
		goIdent(messageDescriptor(t, "temporal.server.api.persistence.v1.ChasmNodeMetadata")))
	require.Equal(t, "ChasmComponentAttributes_Task",
		goIdent(messageDescriptor(t, "temporal.server.api.persistence.v1.ChasmComponentAttributes.Task")))
}
