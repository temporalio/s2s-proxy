package interceptor

import (
	"context"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/api/proxy"
	"go.temporal.io/sdk/converter"
	_ "go.temporal.io/server/api/batch/v1"      // registers the message types
	_ "go.temporal.io/server/api/deployment/v1" // registers the message types
	replication "go.temporal.io/server/api/replication/v1"
	_ "go.temporal.io/server/api/schedule/v1" // registers the message types
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

func TestReadableSystemTypesResolve(t *testing.T) {
	for name := range readableSystemTypes {
		_, err := protoregistry.GlobalTypes.FindMessageByName(name)
		require.NoError(t, err, "readable type %s", name)
		_, excluded := excludedSystemTypes[name]
		require.False(t, excluded, "%s is in both readableSystemTypes and excludedSystemTypes", name)
	}

	for name, reason := range excludedSystemTypes {
		_, err := protoregistry.GlobalTypes.FindMessageByName(name)
		require.NoError(t, err, "excluded type %s", name)
		require.NotEmpty(t, reason, "excluded type %s needs a reason", name)
	}
}

func TestReadableSystemTypesCoverServerPackages(t *testing.T) {
	var missing []string

	for _, pkg := range []protoreflect.FullName{
		"temporal.server.api.batch.v1",
		"temporal.server.api.deployment.v1",
		"temporal.server.api.schedule.v1",
	} {
		seen := 0
		protoregistry.GlobalFiles.RangeFilesByPackage(pkg, func(fd protoreflect.FileDescriptor) bool {
			messages := fd.Messages()
			for i := 0; i < messages.Len(); i++ {
				seen++
				name := messages.Get(i).FullName()
				_, excluded := excludedSystemTypes[name]
				if !readableSystemTypes[name] && !excluded {
					missing = append(missing, string(name))
				}
			}
			return true
		})
		require.NotZero(t, seen, "no messages found in package %s", pkg)
	}

	sort.Strings(missing)
	require.Empty(t, missing, "add these to readableSystemTypes or excludedSystemTypes")
}

func TestReadableSystemTypesHaveNoWrappers(t *testing.T) {
	for _, name := range []protoreflect.FullName{payloadName, payloadsName} {
		_, excluded := excludedSystemTypes[name]
		require.False(t, readableSystemTypes[name], "%s must not be readable", name)
		require.False(t, excluded, "%s must not be excluded", name)
	}
}

// plainPayload is a json/plain payload holding data.
func plainPayload(data string) *common.Payload {
	return &common.Payload{
		Metadata: map[string][]byte{converter.MetadataEncoding: []byte(converter.MetadataEncodingJSON)},
		Data:     []byte(data),
	}
}

// typedPayload is a payload of encoding claiming message type name.
func typedPayload(encoding string, name protoreflect.FullName) *common.Payload {
	return &common.Payload{
		Metadata: map[string][]byte{
			converter.MetadataEncoding:    []byte(encoding),
			converter.MetadataMessageType: []byte(name),
		},
		Data: []byte("{}"),
	}
}

func TestSystemReadable(t *testing.T) {
	args, err := converter.NewProtoPayloadConverter().ToPayload(scheduleArgs())
	require.NoError(t, err)

	markerDetails := plainPayload(`"side effect"`)
	markerHeader := plainPayload(`"header"`)
	marker := &history.MarkerRecordedEventAttributes{
		Details: map[string]*common.Payloads{"data": {Payloads: []*common.Payload{markerDetails}}},
		Header:  &common.Header{Fields: map[string]*common.Payload{"h": markerHeader}},
	}
	result := plainPayload(`{"PageToken":"x"}`)
	completed := &history.ActivityTaskCompletedEventAttributes{Result: &common.Payloads{Payloads: []*common.Payload{result}}}
	signal := &history.WorkflowExecutionSignaledEventAttributes{}
	otherSignal := &history.WorkflowExecutionSignaledEventAttributes{SignalName: "other"}
	serverSignal := &history.WorkflowExecutionSignaledEventAttributes{SignalName: "sync-validation-status"}
	memoValue := plainPayload(`"info"`)

	ctx := t.Context()
	memoCtx := withMemo(withRun(ctx, RunRef{NamespaceID: "id-a", WorkflowID: scheduleID("x"), RunID: "run-a"}),
		map[string]*common.Payload{scheduleMemoKey: memoValue})

	for name, tc := range map[string]struct {
		ctx    context.Context
		parent proto.Message
		p      *common.Payload
		want   bool
		reason string
	}{
		"listed type":                    {ctx, signal, args, true, ""},
		"unlisted type":                  {ctx, signal, typedPayload(converter.MetadataEncodingProtoJSON, "temporal.api.common.v1.WorkflowType"), false, "unlisted_type"},
		"unknown type":                   {ctx, signal, typedPayload(converter.MetadataEncodingProto, "temporal.server.api.future.v1.Args"), false, "unlisted_type"},
		"plain signal input":             {ctx, signal, plainPayload(`{"email":"x"}`), false, "unlisted_position"},
		"plain other signal input":       {ctx, otherSignal, plainPayload(`{"status":"success"}`), false, "unlisted_position"},
		"plain server signal input":      {ctx, serverSignal, plainPayload(`{"status":"success"}`), true, ""},
		"unlisted type on server signal": {ctx, serverSignal, typedPayload(converter.MetadataEncodingProtoJSON, "temporal.api.common.v1.WorkflowType"), false, "unlisted_type"},
		"plain marker details":           {ctx, marker, markerDetails, true, ""},
		"plain marker header":            {ctx, marker.GetHeader(), markerHeader, false, "unlisted_position"},
		"plain activity result":          {ctx, completed, result, true, ""},
		"plain heartbeat details":        {heartbeatCtx(t), nil, plainPayload(`{"PageToken":"x"}`), true, ""},
		"plain server memo value":        {memoCtx, nil, memoValue, true, ""},
		"payloads wrapper under signal":  {ctx, signal, typedPayload(converter.MetadataEncodingProtoJSON, payloadsName), true, ""},
	} {
		t.Run(name, func(t *testing.T) {
			vctx := &proxy.VisitPayloadsContext{Context: tc.ctx, Parent: tc.parent}
			got, reason := systemReadable(vctx, tc.p)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.reason, reason)
			// A memo value is told by pointer, which a wrapped payload never is.
			if tc.ctx != memoCtx {
				require.Equal(t, tc.want, readableAt(vctx)(tc.p), "readableAt")
			}
		})
	}
}

// listedPosition tells a position by the parent message alone, which holds
// only while the field it lists is the parent's one field holding payloads
// directly. A new one would be listed too, unreviewed.
func TestListedPositionsHoldOnePayloadField(t *testing.T) {
	for msg, want := range map[proto.Message]protoreflect.Name{
		&history.MarkerRecordedEventAttributes{}:            "details",
		&history.ActivityTaskCompletedEventAttributes{}:     "result",
		&history.WorkflowExecutionSignaledEventAttributes{}: "input",
	} {
		var direct []protoreflect.Name
		fields := msg.ProtoReflect().Descriptor().Fields()
		for i := range fields.Len() {
			fd := fields.Get(i)
			md := fd.Message()
			if fd.IsMap() {
				md = fd.MapValue().Message()
			}
			if md != nil && (md.FullName() == payloadName || md.FullName() == payloadsName) {
				direct = append(direct, fd.Name())
			}
		}
		require.Equal(t, []protoreflect.Name{want}, direct, "payload fields of %s", msg.ProtoReflect().Descriptor().FullName())
	}
}

// heartbeatCtx returns the visit context the admin walker gives heartbeat
// details, which only a visit can build: the walker records the path.
func heartbeatCtx(t *testing.T) context.Context {
	t.Helper()

	task := &replication.ReplicationTask{Attributes: &replication.ReplicationTask_SyncActivityTaskAttributes{
		SyncActivityTaskAttributes: &replication.SyncActivityTaskAttributes{
			Details: &common.Payloads{Payloads: []*common.Payload{{Data: []byte("details")}}},
		},
	}}

	var got context.Context
	opts := AdminVisitOptions{
		PayloadOptions: &proxy.VisitPayloadsOptions{
			Visitor: func(vctx *proxy.VisitPayloadsContext, in []*common.Payload) ([]*common.Payload, error) {
				got = vctx.Context
				return in, nil
			},
		},
		Opaque: func(string, []byte) error { return nil },
	}
	require.NoError(t, VisitAdminPayloads(t.Context(), streamResponse(task), opts))
	require.NotNil(t, got)

	return got
}
