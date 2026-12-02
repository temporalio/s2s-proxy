package interceptor

import (
	"context"
	"fmt"
	"strings"

	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/failure/v1"
	"go.temporal.io/api/proxy"
	"go.temporal.io/proxy/pkg/codec"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

const (
	// schedulerWorkflowIDPrefix starts the workflow ID of every V1 schedule. A
	// V1 schedule is a system workflow the receiving cluster's own worker runs,
	// with no codec in front of it, so it has to be able to read its payloads.
	schedulerWorkflowIDPrefix = "temporal-sys-scheduler:"
	// schedulerMemoInfoKey is the memo entry the server reads to list schedules.
	// Every other memo entry is the customer's.
	schedulerMemoInfoKey = "ScheduleInfo"

	encodingProto     = "binary/protobuf"
	encodingProtoJSON = "json/protobuf"
	// metadataMessageType names the proto message a payload in encodingProto or
	// encodingProtoJSON holds, as the Temporal SDK writes it.
	metadataMessageType = "messageType"

	publicAPIPrefix = "temporal.api."
)

// inSchedulerExecution reports whether ctx is scoped to a V1 schedule's
// workflow.
func inSchedulerExecution(ctx context.Context) bool {
	return strings.HasPrefix(workflowIDFrom(ctx), schedulerWorkflowIDPrefix)
}

// schedulerAware returns copies of a direction's payload and failure options
// that handle V1 schedules. Everything else they visit as before.
//
// The scheduler's own payloads, such as its StartScheduleArgs input, its update
// and patch signals, its activity results, and its side effects, are never
// sealed, because the scheduler worker on the peer has to decode them. The
// customer data nested inside the few that carry it, schedulerCustomerDataTypes,
// is sealed: a schedule's action input, header, memo, and user metadata, the
// last completion result and failure, and the result of a watched workflow.
// Those payloads are server-encoded protos, so they are decoded by the type
// their metadata names, their nested public messages visited with payloads and
// failures, and reencoded. The schedule's memo is sealed except for
// the entry the server reads. Failures of the scheduler itself are left alone.
//
// Opening, a scheduler payload is opened whole first, in case it was sealed
// whole before this existed, and then the customer data nested inside it.
//
// Either direction, data nested in a payload already sealed or opened is not
// visited twice: sealing passes our sealed payloads through, and opening
// passes through anything that is not sealed.
func schedulerAware(
	payloads *proxy.VisitPayloadsOptions,
	failures *proxy.VisitFailuresOptions,
	failuresAfter, sealing bool,
) (*proxy.VisitPayloadsOptions, *proxy.VisitFailuresOptions) {
	if payloads == nil {
		return nil, failures
	}

	nested := AdminVisitOptions{PayloadOptions: payloads, FailureOptions: failures, FailuresAfter: failuresAfter}
	visit := payloads.Visitor

	aware := *payloads
	hook := payloads.ContextHook
	aware.ContextHook = func(ctx context.Context, m proto.Message) (context.Context, error) {
		if hook != nil {
			var err error
			if ctx, err = hook(ctx, m); err != nil {
				return nil, err
			}
		}
		if memo, ok := m.(*common.Memo); ok && inSchedulerExecution(ctx) {
			ctx = withMemoEntries(ctx, memo)
		}
		return ctx, nil
	}
	aware.Visitor = func(ctx *proxy.VisitPayloadsContext, ps []*common.Payload) ([]*common.Payload, error) {
		if !inSchedulerExecution(ctx) {
			return visit(ctx, ps)
		}

		if key, ok := memoKey(ctx, ps); ok {
			if sealing && key == schedulerMemoInfoKey {
				return ps, nil
			}
			return visit(ctx, ps)
		}

		out := ps
		if !sealing {
			var err error
			if out, err = visit(ctx, ps); err != nil {
				return nil, err
			}
		}

		visited := make([]*common.Payload, len(out))
		for i, p := range out {
			var err error
			if visited[i], err = visitSchedulerPayload(ctx, nested, p, sealing); err != nil {
				return nil, err
			}
		}

		return visited, nil
	}

	if failures == nil || !sealing {
		return &aware, failures
	}

	encode := failures.Visitor
	awareFailures := *failures
	awareFailures.Visitor = func(ctx *proxy.VisitFailuresContext, f *failure.Failure) error {
		if inSchedulerExecution(ctx) {
			return nil
		}
		return encode(ctx, f)
	}

	return &aware, &awareFailures
}

// memoKey returns the key of the memo entry ps is, and whether it is one: from
// the context for a memo held by a server-internal message, or else from the
// entries withMemoEntries took of a public message's memo.
func memoKey(ctx *proxy.VisitPayloadsContext, ps []*common.Payload) (string, bool) {
	if key, ok := memoKeyFrom(ctx); ok {
		return key, true
	}

	if _, ok := ctx.Parent.(*common.Memo); !ok {
		return "", false
	}

	// A memo entry under a key that cannot be found is still the customer's.
	entries, _ := ctx.Value(memoEntriesKey{}).(map[*common.Payload]string)
	if len(ps) != 1 {
		return "", true
	}
	return entries[ps[0]], true
}

// memoEntriesKey is where withMemoEntries leaves the key of each payload of the
// memo about to be visited.
type memoEntriesKey struct{}

// withMemoEntries returns ctx carrying the key of each of memo's payloads. The
// visitor may run on many memo entries at once, each writing its result back
// into the memo's map, so the keys are taken before the visit starts rather
// than read from the map during it.
func withMemoEntries(ctx context.Context, memo *common.Memo) context.Context {
	entries := make(map[*common.Payload]string, len(memo.GetFields()))
	for key, p := range memo.GetFields() {
		entries[p] = key
	}

	return context.WithValue(ctx, memoEntriesKey{}, entries)
}

// schedulerCustomerDataTypes are the scheduler's own payload types that carry
// customer data, which visitSchedulerPayload looks inside. Every other payload
// of a V1 schedule is the scheduler's alone and crosses as it is. That includes
// protos holding public messages that are not the customer's: the SDK stores a
// side effect's result as a Payloads proto, so the scheduler's tweakables and
// caches are wrapped in exactly the messages customer data comes in.
var schedulerCustomerDataTypes = map[protoreflect.FullName]bool{
	// Workflow and continue-as-new input: the schedule's action, and the last
	// completion result and failure.
	"temporal.server.api.schedule.v1.StartScheduleArgs": true,
	// The update signal: the new schedule's action.
	"temporal.server.api.schedule.v1.FullUpdateRequest": true,
	// Activity and local activity result: a watched workflow's result or failure.
	"temporal.server.api.schedule.v1.WatchWorkflowResponse": true,
}

// visitSchedulerPayload visits the customer data nested in p, a payload of a V1
// schedule's own, and returns p reencoded, or p itself when it is not one of
// schedulerCustomerDataTypes.
//
// One of them that cannot be decoded may hold customer data the visit cannot
// see, so sealing fails rather than send it on unsealed, while opening passes it
// through, the way opening never refuses opaque data.
func visitSchedulerPayload(ctx context.Context, opts AdminVisitOptions, p *common.Payload, sealing bool) (*common.Payload, error) {
	encoding := string(p.GetMetadata()[codec.MetadataEncoding])
	if encoding != encodingProto && encoding != encodingProtoJSON {
		return p, nil
	}
	if !schedulerCustomerDataTypes[protoreflect.FullName(p.GetMetadata()[metadataMessageType])] {
		return p, nil
	}

	msg, err := decodeProtoPayload(p, encoding)
	if err != nil {
		if sealing {
			return nil, fmt.Errorf("cannot seal the data nested in a schedule payload: %w", err)
		}
		return p, nil //nolint:nilerr // opening passes what it cannot read through
	}

	if err := visitNested(ctx, opts, msg); err != nil {
		return nil, err
	}

	var data []byte
	if encoding == encodingProto {
		data, err = proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	} else {
		data, err = protojson.Marshal(msg)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to reencode schedule payload: %w", err)
	}

	out := proto.Clone(p).(*common.Payload)
	out.Data = data
	return out, nil
}

// decodeProtoPayload decodes p, in encoding, into the message its metadata
// names.
func decodeProtoPayload(p *common.Payload, encoding string) (proto.Message, error) {
	name := protoreflect.FullName(p.GetMetadata()[metadataMessageType])
	mt, err := protoregistry.GlobalTypes.FindMessageByName(name)
	if err != nil {
		return nil, fmt.Errorf("unknown message type %q: %w", name, err)
	}

	msg := mt.New().Interface()
	if encoding == encodingProto {
		err = proto.Unmarshal(p.GetData(), msg)
	} else {
		err = protojson.Unmarshal(p.GetData(), msg)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to decode %s: %w", name, err)
	}

	return msg, nil
}

// visitNested visits the payloads and failures in m. Public messages go to
// visitPublic, which knows all of theirs. Server-internal messages, such as the
// scheduler's InternalState, are walked field by field down to the public
// messages and payloads they hold.
func visitNested(ctx context.Context, opts AdminVisitOptions, m proto.Message) error {
	name := m.ProtoReflect().Descriptor().FullName()
	if name == payloadMessageName {
		return visitPayloadInPlace(ctx, opts, m.(*common.Payload))
	}
	if strings.HasPrefix(string(name), publicAPIPrefix) {
		return visitPublic(ctx, opts, m)
	}

	var err error
	visit := func(v protoreflect.Value) bool {
		err = visitNested(ctx, opts, v.Message().Interface())
		return err == nil
	}

	m.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsMap():
			if fd.MapValue().Message() != nil {
				v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool { return visit(mv) })
			}
		case fd.Message() == nil:
		case fd.IsList():
			for i := 0; i < v.List().Len() && err == nil; i++ {
				visit(v.List().Get(i))
			}
		default:
			visit(v)
		}
		return err == nil
	})

	return err
}

const payloadMessageName protoreflect.FullName = "temporal.api.common.v1.Payload"
