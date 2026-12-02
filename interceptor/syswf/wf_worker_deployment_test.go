package syswf

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// A server upgrade that adds or removes a message of the deployment packages fails here, so that it is listed, or
// dropped, on purpose.
func TestDeploymentMessagesAreTheServers(t *testing.T) {
	for pkg, listed := range map[string][]string{
		deploymentPackage:    deploymentMessageNames,
		deploymentAPIPackage: deploymentAPIMessageNames,
		computeAPIPackage:    computeAPIMessageNames,
	} {
		var registered []string
		protoregistry.GlobalTypes.RangeMessages(func(mt protoreflect.MessageType) bool {
			d := mt.Descriptor()
			if string(d.ParentFile().Package()) == pkg && d.Parent() == d.ParentFile() {
				registered = append(registered, string(d.FullName()))
			}
			return true
		})

		require.ElementsMatch(t, registered, listed, pkg)

		for _, name := range listed {
			require.Contains(t, workerDeployment.Messages, name)
		}
	}
}
