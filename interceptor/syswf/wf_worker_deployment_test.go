package syswf

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	deploymentspb "go.temporal.io/server/api/deployment/v1"
	"go.temporal.io/server/common/payload"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

func deploymentPayload(t *testing.T, name string) *common.Payload {
	t.Helper()

	data, err := protojson.Marshal(&deploymentspb.DemoteVersionSignalArgs{})
	require.NoError(t, err)

	return &common.Payload{
		Metadata: map[string][]byte{metadataEncoding: []byte("json/protobuf"), metadataMessageType: []byte(name)},
		Data:     data,
	}
}

func TestWorkerDeploymentPayloads(t *testing.T) {
	visit := func(*common.Payloads) error { return errors.New("nothing here is sealed") }

	t.Run("a message of the deployment package is left as it is", func(t *testing.T) {
		p := deploymentPayload(t, "temporal.server.api.deployment.v1.DemoteVersionSignalArgs")
		want := append([]byte(nil), p.GetData()...)

		require.NoError(t, workerDeployment{}.Payload(Payload{Payload: p, Visit: visit}))
		require.Equal(t, want, p.GetData())
	})

	t.Run("a plain value is left as it is", func(t *testing.T) {
		p := payload.EncodeString("value")
		require.NoError(t, workerDeployment{}.Payload(Payload{Payload: p, Visit: visit}))
		require.Equal(t, payload.EncodeString("value").GetData(), p.GetData())
	})

	for name, messageType := range map[string]string{
		"an unknown message of the package": "temporal.server.api.deployment.v1.Surprise",
		"a message of another package":      "temporal.server.api.schedule.v1.StartScheduleArgs",
		"a nested message name":             "temporal.server.api.deployment.v1.DemoteVersionSignalArgs.Surprise",
		"no message type":                   "",
	} {
		t.Run(name+" is an error", func(t *testing.T) {
			p := deploymentPayload(t, messageType)
			require.Error(t, workerDeployment{}.Payload(Payload{Payload: p, Visit: visit}))
		})
	}
}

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
		_, ok := deploymentMessages[name]
		require.True(t, ok, name)
	}
}
