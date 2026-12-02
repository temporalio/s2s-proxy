package syswf

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// A server upgrade that adds or removes a message of the deployment package
// fails here, so that it is listed, or dropped, on purpose.
func TestDeploymentMessagesAreTheServers(t *testing.T) {
	var registered []string
	protoregistry.GlobalTypes.RangeMessages(func(mt protoreflect.MessageType) bool {
		d := mt.Descriptor()
		if d.ParentFile().Package() == deploymentPackage && d.Parent() == d.ParentFile() {
			registered = append(registered, string(d.FullName()))
		}
		return true
	})

	require.ElementsMatch(t, registered, deploymentMessageNames)

	for _, name := range deploymentMessageNames {
		require.Contains(t, workerDeployment.Messages, name)
	}
	require.Len(t, workerDeployment.Messages, len(deploymentMessageNames))
}
