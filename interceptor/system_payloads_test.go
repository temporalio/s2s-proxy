package interceptor

import (
	"context"
	"os"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/proxy"
	schedulepb "go.temporal.io/api/schedule/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/sdk/converter"
	persistence "go.temporal.io/server/api/persistence/v1"
	schedulespb "go.temporal.io/server/api/schedule/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/durationpb"
)

func scheduleArgs() *schedulespb.StartScheduleArgs {
	return &schedulespb.StartScheduleArgs{
		Schedule: &schedulepb.Schedule{
			Spec: &schedulepb.ScheduleSpec{
				Interval: []*schedulepb.IntervalSpec{{Interval: durationpb.New(time.Hour)}},
			},
			Action: &schedulepb.ScheduleAction{
				Action: &schedulepb.ScheduleAction_StartWorkflow{
					StartWorkflow: &workflowpb.NewWorkflowExecutionInfo{
						WorkflowId: "wf",
						Input:      &common.Payloads{Payloads: []*common.Payload{{Data: []byte("input")}}},
						Memo:       &common.Memo{Fields: map[string]*common.Payload{"m": {Data: []byte("memo")}}},
						Header:     &common.Header{Fields: map[string]*common.Payload{"h": {Data: []byte("header")}}},
					},
				},
			},
		},
	}
}

func TestVisitNestedScheduleArgs(t *testing.T) {
	for name, pc := range map[string]converter.PayloadConverter{
		"binary/protobuf": converter.NewProtoPayloadConverter(),
		"json/protobuf":   converter.NewProtoJSONPayloadConverter(),
	} {
		t.Run(name, func(t *testing.T) {
			in, err := pc.ToPayload(scheduleArgs())
			require.NoError(t, err)
			before := proto.Clone(in).(*common.Payload)

			var calls atomic.Int32
			out, err := visitNested(context.Background(), in, sealOpts(&calls), nil)
			require.NoError(t, err)
			require.EqualValues(t, 3, calls.Load())
			require.True(t, proto.Equal(before, in), "input payload was modified")
			require.Equal(t, in.GetMetadata(), out.GetMetadata())

			got := &schedulespb.StartScheduleArgs{}
			require.NoError(t, pc.FromPayload(out, got))

			start := got.GetSchedule().GetAction().GetStartWorkflow()
			require.Equal(t, "sealed:input", string(start.GetInput().GetPayloads()[0].GetData()))
			require.Equal(t, "sealed:memo", string(start.GetMemo().GetFields()["m"].GetData()))
			require.Equal(t, "sealed:header", string(start.GetHeader().GetFields()["h"].GetData()))
			require.True(t, proto.Equal(scheduleArgs().GetSchedule().GetSpec(), got.GetSchedule().GetSpec()))
		})
	}
}

func TestVisitNestedUnknownType(t *testing.T) {
	for name, md := range map[string]map[string][]byte{
		"missing":      {"encoding": []byte("binary/protobuf")},
		"unregistered": {"encoding": []byte("binary/protobuf"), "messageType": []byte("acme.v1.Nope")},
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			out, err := visitNested(context.Background(), &common.Payload{Metadata: md, Data: []byte("x")}, sealOpts(&calls), nil)
			require.Error(t, err)
			require.Nil(t, out)
			require.Zero(t, calls.Load())
		})
	}
}

func TestVisitNestedPlainJSON(t *testing.T) {
	in := &common.Payload{Metadata: map[string][]byte{"encoding": []byte("json/plain")}, Data: []byte(`{"a":1}`)}

	var calls atomic.Int32
	out, err := visitNested(context.Background(), in, sealOpts(&calls), nil)
	require.NoError(t, err)
	require.Same(t, in, out)
	require.Zero(t, calls.Load())
}

// A nested message with no payloads is handed back as it was, not re-encoded.
func TestVisitNestedNoPayloads(t *testing.T) {
	args := scheduleArgs()
	args.Schedule.Action = nil
	in, err := converter.NewProtoPayloadConverter().ToPayload(args)
	require.NoError(t, err)

	var calls atomic.Int32
	out, err := visitNested(context.Background(), in, sealOpts(&calls), nil)
	require.NoError(t, err)
	require.Same(t, in, out)
	require.Zero(t, calls.Load())
}

// ActivityInfo can hold payloads, but the generated visitor only reaches it
// inside mutable state, so on its own it must not pass unread.
func TestVisitNestedUncoveredType(t *testing.T) {
	in, err := converter.NewProtoPayloadConverter().ToPayload(&persistence.ActivityInfo{
		LastHeartbeatDetails: &common.Payloads{Payloads: []*common.Payload{{Data: []byte("details")}}},
	})
	require.NoError(t, err)

	var calls atomic.Int32
	out, err := visitNested(context.Background(), in, sealOpts(&calls), nil)
	require.ErrorContains(t, err, "temporal.server.api.persistence.v1.ActivityInfo")
	require.Nil(t, out)
	require.Zero(t, calls.Load())
}

// A type that cannot hold a payload has nothing to visit and passes unchanged.
func TestVisitNestedPayloadFreeType(t *testing.T) {
	in, err := converter.NewProtoPayloadConverter().ToPayload(durationpb.New(time.Minute))
	require.NoError(t, err)

	var calls atomic.Int32
	out, err := visitNested(context.Background(), in, sealOpts(&calls), nil)
	require.NoError(t, err)
	require.Same(t, in, out)
	require.Zero(t, calls.Load())
}

func TestCanHoldPayload(t *testing.T) {
	for name, want := range map[string]bool{
		"temporal.api.common.v1.Payload":                true,
		"temporal.api.failure.v1.Failure":               true, // recursive through cause
		"google.protobuf.Any":                           true,
		"temporal.server.api.schedule.v1.InternalState": true,
		"google.protobuf.Duration":                      false,
		"google.protobuf.Struct":                        false, // recursive through Value and ListValue
		"temporal.api.common.v1.Memo":                   true,  // payloads only as map values
	} {
		t.Run(name, func(t *testing.T) {
			mt, err := protoregistry.GlobalTypes.FindMessageByName(protoreflect.FullName(name))
			require.NoError(t, err)
			require.Equal(t, want, canHoldPayload(mt.Descriptor()))
		})
	}
}

// A bare Payload is a wrapper too, and plain data inside it stays readable.
func TestVisitNestedBarePayload(t *testing.T) {
	in, err := converter.NewProtoPayloadConverter().ToPayload(&common.Payload{Data: []byte("x")})
	require.NoError(t, err)

	var calls atomic.Int32
	out, err := visitNested(context.Background(), in, sealOpts(&calls), nil)
	require.NoError(t, err)
	require.Same(t, in, out)
	require.Zero(t, calls.Load())
}

// nestedRoots holds exactly the messages of nestedPackages that canHoldPayload
// says can hold a payload, and each has a case in the generated visitor.
func TestNestedRootsMatchNestedPackages(t *testing.T) {
	src, err := os.ReadFile("admin_payloads_gen.go")
	require.NoError(t, err)

	pkgs := map[protoreflect.FullName]bool{}
	for _, p := range nestedPackages {
		pkgs[protoreflect.FullName(p)] = true
	}

	want := map[string]bool{}
	protoregistry.GlobalTypes.RangeMessages(func(mt protoreflect.MessageType) bool {
		md := mt.Descriptor()
		if pkgs[md.ParentFile().Package()] && canHoldPayload(md) {
			want[string(md.FullName())] = true
		}
		return true
	})
	require.NotEmpty(t, want)
	require.Equal(t, want, nestedRoots)

	for name := range nestedRoots {
		mt, err := protoregistry.GlobalTypes.FindMessageByName(protoreflect.FullName(name))
		require.NoError(t, err, name)
		goName := reflect.TypeOf(mt.Zero().Interface()).Elem().Name()
		require.Regexp(t, `(?m)^\tcase \*\w+\.`+goName+`:$`, string(src), "%s has no case in the generated visitor", name)
	}
}

func TestVisitNestedRequiresVisitor(t *testing.T) {
	in, err := converter.NewProtoPayloadConverter().ToPayload(scheduleArgs())
	require.NoError(t, err)

	for name, opts := range map[string]AdminVisitOptions{
		"no options": {},
		"no visitor": {PayloadOptions: &proxy.VisitPayloadsOptions{}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := visitNested(context.Background(), in, opts, nil)
			require.ErrorContains(t, err, "requires a payload visitor")
		})
	}
}

// System workflows pass their own server messages as signal, query, update,
// and activity payloads, and the customer payloads inside them are visited.
func TestVisitNestedSystemMessages(t *testing.T) {
	pc := converter.NewProtoJSONPayloadConverter()

	t.Run("WatchWorkflowResponse", func(t *testing.T) {
		in, err := pc.ToPayload(&schedulespb.WatchWorkflowResponse{
			ResultFailure: &schedulespb.WatchWorkflowResponse_Result{
				Result: &common.Payloads{Payloads: []*common.Payload{{Data: []byte("result")}}},
			},
		})
		require.NoError(t, err)

		var calls atomic.Int32
		out, err := visitNested(context.Background(), in, sealOpts(&calls), nil)
		require.NoError(t, err)
		require.EqualValues(t, 1, calls.Load())

		got := &schedulespb.WatchWorkflowResponse{}
		require.NoError(t, pc.FromPayload(out, got))
		require.Equal(t, "sealed:result", string(got.GetResult().GetPayloads()[0].GetData()))
	})

	t.Run("FullUpdateRequest", func(t *testing.T) {
		in, err := pc.ToPayload(&schedulespb.FullUpdateRequest{Schedule: scheduleArgs().GetSchedule()})
		require.NoError(t, err)

		var calls atomic.Int32
		out, err := visitNested(context.Background(), in, sealOpts(&calls), nil)
		require.NoError(t, err)
		require.EqualValues(t, 3, calls.Load())

		got := &schedulespb.FullUpdateRequest{}
		require.NoError(t, pc.FromPayload(out, got))
		start := got.GetSchedule().GetAction().GetStartWorkflow()
		require.Equal(t, "sealed:input", string(start.GetInput().GetPayloads()[0].GetData()))
	})
}

// The SDK wraps marker values, such as a MutableSideEffect result, in a
// Payloads. The wrapper is not the customer's: what it holds is visited as a
// nested payload of its own.
func TestVisitNestedWrapper(t *testing.T) {
	pc := converter.NewProtoPayloadConverter()

	t.Run("plain inner payload stays readable", func(t *testing.T) {
		policies := &common.Payload{Metadata: map[string][]byte{"encoding": []byte("json/plain")}, Data: []byte(`{"a":1}`)}
		in, err := pc.ToPayload(&common.Payloads{Payloads: []*common.Payload{policies}})
		require.NoError(t, err)

		var calls atomic.Int32
		out, err := visitNested(context.Background(), in, sealOpts(&calls), nil)
		require.NoError(t, err)
		require.Same(t, in, out)
		require.Zero(t, calls.Load())
	})

	t.Run("system message inside has its payloads visited", func(t *testing.T) {
		args, err := converter.NewProtoJSONPayloadConverter().ToPayload(scheduleArgs())
		require.NoError(t, err)
		in, err := pc.ToPayload(&common.Payloads{Payloads: []*common.Payload{args}})
		require.NoError(t, err)

		var calls atomic.Int32
		out, err := visitNested(context.Background(), in, sealOpts(&calls), nil)
		require.NoError(t, err)
		require.EqualValues(t, 3, calls.Load())

		wrapper := &common.Payloads{}
		require.NoError(t, pc.FromPayload(out, wrapper))
		require.Len(t, wrapper.GetPayloads(), 1)
		inner := wrapper.GetPayloads()[0]
		require.Equal(t, args.GetMetadata(), inner.GetMetadata())

		got := &schedulespb.StartScheduleArgs{}
		require.NoError(t, converter.NewProtoJSONPayloadConverter().FromPayload(inner, got))
		require.Equal(t, "sealed:input", string(got.GetSchedule().GetAction().GetStartWorkflow().GetInput().GetPayloads()[0].GetData()))
	})

	t.Run("nesting too deep is an error", func(t *testing.T) {
		p := &common.Payload{Metadata: map[string][]byte{"encoding": []byte("json/plain")}, Data: []byte("1")}
		for range 10 {
			var err error
			p, err = pc.ToPayload(p)
			require.NoError(t, err)
		}

		var calls atomic.Int32
		_, err := visitNested(context.Background(), p, sealOpts(&calls), nil)
		require.ErrorContains(t, err, "nested too deep")
		require.Zero(t, calls.Load())
	})
}

// unknownField is a field no schema here knows, as a newer server could write.
func unknownField() []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, 999, protowire.BytesType), []byte("from the future"))
}

// A binary/protobuf message with fields this proxy's protos do not know could
// hold a payload no visitor sees, so it is a decode error, at any depth.
// Opening passes such a payload on; sealing seals it whole (see
// TestVisitNestedSealsBadWrappersWhole).
func TestVisitNestedRefusesUnknownFields(t *testing.T) {
	for name, edit := range map[string]func(*schedulespb.StartScheduleArgs){
		"top level": func(a *schedulespb.StartScheduleArgs) { a.ProtoReflect().SetUnknown(unknownField()) },
		"nested": func(a *schedulespb.StartScheduleArgs) {
			a.GetSchedule().GetSpec().ProtoReflect().SetUnknown(unknownField())
		},
		"in a list": func(a *schedulespb.StartScheduleArgs) {
			a.GetSchedule().GetSpec().GetInterval()[0].ProtoReflect().SetUnknown(unknownField())
		},
		"in a map value": func(a *schedulespb.StartScheduleArgs) {
			a.GetSchedule().GetAction().GetStartWorkflow().GetMemo().GetFields()["m"].ProtoReflect().SetUnknown(unknownField())
		},
	} {
		t.Run(name, func(t *testing.T) {
			args := scheduleArgs()
			edit(args)
			in, err := converter.NewProtoPayloadConverter().ToPayload(args)
			require.NoError(t, err)

			var calls atomic.Int32
			out, err := visitNested(context.Background(), in, sealOpts(&calls), nil)
			require.Nil(t, out)
			var decodeErr *nestedDecodeError
			require.ErrorAs(t, err, &decodeErr)
			require.Equal(t, "unknown_fields", decodeErr.reason)
			require.Zero(t, calls.Load())
		})
	}
}

// Every way a nested payload can fail to be seen into is a nestedDecodeError,
// which the open side can tell from a failure to open.
func TestVisitNestedDecodeFailuresAreTyped(t *testing.T) {
	uncovered, err := converter.NewProtoPayloadConverter().ToPayload(&persistence.ActivityInfo{
		LastHeartbeatDetails: &common.Payloads{Payloads: []*common.Payload{{Data: []byte("details")}}},
	})
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		p      *common.Payload
		reason string
	}{
		"no message type": {&common.Payload{Metadata: map[string][]byte{"encoding": []byte("binary/protobuf")}}, "unknown_message_type"},
		"unregistered type": {&common.Payload{Metadata: map[string][]byte{
			"encoding": []byte("binary/protobuf"), "messageType": []byte("acme.v1.Nope"),
		}}, "unknown_message_type"},
		"json unknown field": {&common.Payload{Metadata: map[string][]byte{
			"encoding": []byte("json/protobuf"), "messageType": []byte("temporal.server.api.schedule.v1.StartScheduleArgs"),
		}, Data: []byte(`{"fromTheFuture":1}`)}, "decode_failed"},
		"uncovered type": {uncovered, "uncovered_type"},
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			_, err := visitNested(context.Background(), tc.p, sealOpts(&calls), nil)
			var decodeErr *nestedDecodeError
			require.ErrorAs(t, err, &decodeErr)
			require.Equal(t, tc.reason, decodeErr.reason)
		})
	}
}

// When sealing, a payload this proxy cannot see into is handed whole to the
// visitor and sealed, not an error, and reported with its reason: a wrapper is
// no listed type, and a listed type that does not decode cleanly, such as one
// an older server wrote with fields since removed, is undecodable. Opening,
// with no wrapped, still reports them all.
func TestVisitNestedSealsBadWrappersWhole(t *testing.T) {
	pc := converter.NewProtoJSONPayloadConverter()
	wrap := func(p *common.Payload) *common.Payload {
		out, err := pc.ToPayload(&common.Payloads{Payloads: []*common.Payload{p}})
		require.NoError(t, err)
		return out
	}

	garbage := &common.Payload{Metadata: map[string][]byte{
		"encoding": []byte("json/protobuf"), "messageType": []byte(payloadsName),
	}, Data: []byte("garbage")}

	unknown := &common.Payload{Metadata: map[string][]byte{
		"encoding": []byte("binary/protobuf"), "messageType": []byte(payloadsName),
	}}
	data, err := proto.Marshal(&common.Payloads{Payloads: []*common.Payload{{Data: []byte("x")}}})
	require.NoError(t, err)
	unknown.Data = append(data, unknownField()...)

	deep := &common.Payload{Metadata: map[string][]byte{"encoding": []byte("json/plain")}, Data: []byte("1")}
	for range maxWrapperDepth + 2 {
		deep = wrap(deep)
	}

	args := scheduleArgs()
	args.ProtoReflect().SetUnknown(unknownField())
	listed, err := converter.NewProtoPayloadConverter().ToPayload(args)
	require.NoError(t, err)

	listedJSON := &common.Payload{Metadata: map[string][]byte{
		"encoding": []byte("json/protobuf"), "messageType": []byte("temporal.server.api.schedule.v1.StartScheduleArgs"),
	}, Data: []byte(`{"fromTheFuture":1}`)}

	readable := func(*common.Payload) bool { return true }
	for name, tc := range map[string]struct {
		p      *common.Payload
		reason string
	}{
		"undecodable":                       {garbage, unlistedType},
		"undecodable, wrapped":              {wrap(garbage), unlistedType},
		"unknown fields":                    {unknown, unlistedType},
		"unknown fields, wrapped":           {wrap(unknown), unlistedType},
		"too deep":                          {deep, unlistedType},
		"listed type, unknown fields":       {listed, undecodable},
		"listed type, unknown fields, wrap": {wrap(listed), undecodable},
		"listed type, bad json":             {listedJSON, undecodable},
		"listed type, bad json, wrapped":    {wrap(listedJSON), undecodable},
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			var reasons []string
			opts := sealOpts(&calls)
			opts.sealedWhole = func(_ *common.Payload, reason string) { reasons = append(reasons, reason) }
			_, err := visitNested(context.Background(), tc.p, opts, readable)
			require.NoError(t, err)
			require.EqualValues(t, 1, calls.Load(), "the bad payload is handed whole to the visitor")
			require.Equal(t, []string{tc.reason}, reasons)

			_, err = visitNested(context.Background(), tc.p, sealOpts(&calls), nil)
			var decodeErr *nestedDecodeError
			require.ErrorAs(t, err, &decodeErr, "opening is unchanged")
		})
	}
}
