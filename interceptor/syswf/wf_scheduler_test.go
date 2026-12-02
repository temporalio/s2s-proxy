package syswf

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/proxy"
	"go.temporal.io/api/workflowservice/v1"
	schedspb "go.temporal.io/server/api/schedule/v1"
	"go.temporal.io/server/common/payload"
	"google.golang.org/protobuf/proto"
)

// sealedThrough runs policy over every payload of m, a public API message, the way the encryptor does,
// so that a test sees the position the proxy library reports for each.
func sealedThrough(t *testing.T, p *Policy, m proto.Message) {
	t.Helper()

	require.NoError(t, proxy.VisitPayloads(context.Background(), m, proxy.VisitPayloadsOptions{
		SkipSearchAttributes: true,
		Visitor: func(ctx *proxy.VisitPayloadsContext, ps []*common.Payload) ([]*common.Payload, error) {
			for _, pl := range ps {
				if err := p.Payload(Payload{Parent: ctx.Parent, Payload: pl, Sealer: stubSealer(false, nil)}); err != nil {
					return nil, err
				}
			}
			return ps, nil
		},
	}))
}

// The scheduler's worker decodes the ScheduleInfo memo field and nothing else in a memo.
func TestSchedulerLeavesOnlyItsOwnMemoFieldReadable(t *testing.T) {
	memo := &common.Memo{Fields: map[string]*common.Payload{
		"ScheduleInfo": payload.EncodeString("info"),
		"customer":     payload.EncodeString("secret"),
	}}

	sealedThrough(t, scheduler, memo)

	require.False(t, sealedPayload(memo.GetFields()["ScheduleInfo"]), "the worker decodes it")
	require.True(t, sealedPayload(memo.GetFields()["customer"]), "a customer's memo field is user data")
}

// The SDK's markers carry the scheduler's side effects, which its worker replays.
func TestSchedulerLeavesItsMarkersReadable(t *testing.T) {
	marker := &historypb.MarkerRecordedEventAttributes{
		MarkerName: "MutableSideEffect",
		Details:    map[string]*common.Payloads{"side-effect-id": {Payloads: []*common.Payload{payload.EncodeString("tweakables_5")}}},
	}

	sealedThrough(t, scheduler, marker)

	require.False(t, sealedPayload(marker.GetDetails()["side-effect-id"].GetPayloads()[0]))
}

// Anything of a schedule's run that no position names is sealed, such as a signal's input.
func TestSchedulerSealsWhatNoPositionNames(t *testing.T) {
	signal := &historypb.WorkflowExecutionSignaledEventAttributes{
		SignalName: "update",
		Input:      &common.Payloads{Payloads: []*common.Payload{payload.EncodeString("secret")}},
	}

	sealedThrough(t, scheduler, signal)

	require.True(t, sealedPayload(signal.GetInput().GetPayloads()[0]))
}

func startWorkflowRequestPayload(t *testing.T) *common.Payload {
	t.Helper()

	request := &schedspb.StartWorkflowRequest{Request: &workflowservice.StartWorkflowExecutionRequest{
		WorkflowId: "target",
		Input:      &common.Payloads{Payloads: []*common.Payload{payload.EncodeString("secret")}},
		Memo:       &common.Memo{Fields: map[string]*common.Payload{"m": payload.EncodeString("secret")}},
		Header:     &common.Header{Fields: map[string]*common.Payload{"h": payload.EncodeString("secret")}},
	}}

	return protoPayload(t, "json/protobuf", "temporal.server.api.schedule.v1.StartWorkflowRequest", request)
}

// A server-internal message is walked by descriptor, since the proxy library reaches nothing in it. The input,
// memo and header of the workflow a schedule starts are all sealed, and what the worker reads is not.
func TestSchedulerSealsEverythingInAServerMessage(t *testing.T) {
	p := startWorkflowRequestPayload(t)

	require.NoError(t, scheduler.Payload(Payload{Payload: p, Sealer: stubSealer(false, nil)}))

	got := &schedspb.StartWorkflowRequest{}
	require.NoError(t, codecs["json/protobuf"].unmarshal(p.GetData(), got))

	request := got.GetRequest()
	require.Equal(t, "target", request.GetWorkflowId(), "the rest stays readable")
	require.True(t, sealedPayload(request.GetInput().GetPayloads()[0]))
	require.True(t, sealedPayload(request.GetMemo().GetFields()["m"]))
	require.True(t, sealedPayload(request.GetHeader().GetFields()["h"]))
	require.False(t, contains(t, got, "secret"))
}

func TestSchedulerPropagatesASealingError(t *testing.T) {
	sealer := stubSealer(false, nil)
	sealer.Payloads = func([]*common.Payload) ([]*common.Payload, error) { return nil, errors.New("boom") }

	require.Error(t, scheduler.Payload(Payload{Payload: startWorkflowRequestPayload(t), Sealer: sealer}))
}

// A sealing step that leaves a payload readable is an error, not a leak.
func TestPolicyFailsWhenSealingLeavesAPayloadReadable(t *testing.T) {
	forgetful := stubSealer(false, nil)
	forgetful.Payloads = func(ps []*common.Payload) ([]*common.Payload, error) { return ps, nil }

	t.Run("a message", func(t *testing.T) {
		require.ErrorContains(t, scheduler.Payload(Payload{Payload: startWorkflowRequestPayload(t), Sealer: forgetful}), "readable")
	})

	t.Run("a payload", func(t *testing.T) {
		require.ErrorContains(t, scheduler.Payload(Payload{Payload: payload.EncodeString("x"), Sealer: forgetful}), "readable")
	})
}

// The SDK wraps the value of a MutableSideEffect marker in a bare Payloads. The scheduler's worker
// reads the tweakables in it on every replay, and cannot read them sealed. Found by the compatibility
// suite in saas-s2s-proxy, where the Cloud scheduler panicked decoding them.
func TestSchedulerLeavesAMarkersPayloadsWrapperReadable(t *testing.T) {
	wrapper := &common.Payloads{Payloads: []*common.Payload{payload.EncodeString(`{"Version":9}`)}}
	p := protoPayload(t, "binary/protobuf", "temporal.api.common.v1.Payloads", wrapper)
	want := string(p.GetData())

	require.NoError(t, scheduler.Payload(Payload{Payload: p, Sealer: stubSealer(false, nil)}))
	require.Equal(t, want, string(p.GetData()))
}
