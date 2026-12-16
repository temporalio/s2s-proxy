package interceptor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/proxy"
	"go.temporal.io/sdk/converter"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

const (
	payloadName  protoreflect.FullName = "temporal.api.common.v1.Payload"
	payloadsName protoreflect.FullName = "temporal.api.common.v1.Payloads"
	anyName      protoreflect.FullName = "google.protobuf.Any"
)

// visitNested runs opts.PayloadOptions.Visitor over the payloads nested inside
// p, a proto-encoded payload of a system workflow run, such as the scheduler's
// StartScheduleArgs. p itself stays readable so the server can run the
// workflow, while the customer payloads inside it, like the input of the
// workflow a schedule starts, are visited like any other. The nested payloads
// get the plain visitor and nothing else: they belong to the customer, not to
// the system run. A Payload or Payloads is only a wrapper, which the SDK uses
// for values such as a MutableSideEffect result, so what it holds is visited
// as a nested payload in turn rather than handed to the visitor, to at most
// maxWrapperDepth wrappers deep.
//
// wrapped, when set, says which payloads held by a wrapper stay readable, as
// sealing needs: one it rejects is handed whole to the visitor instead of
// being looked into, and so is a wrapper, p included, that does not decode
// cleanly or sits maxWrapperDepth wrappers deep. Nil, as opening needs, hands the visitor whole any that
// is sealed, so one sealed whole inside a wrapper is opened, and looks into
// the rest. One sealed whole holds nothing sealed apart, so what it opens to
// is not looked into: it may well be a type this proxy cannot read.
//
// It returns a new payload with p's metadata and encoding and the visited
// message re-encoded as its data, or p itself when the visitor was never
// called. Payloads not encoded as proto are returned as they are. A proto
// payload whose message type is missing or unknown is a nestedDecodeError,
// since its contents cannot be checked, and so is one that does not decode
// cleanly or whose message can hold payloads that no visitor reaches. When
// sealing, such a payload is handed whole to the visitor instead, so it
// crosses sealed rather than failing the message. A message that cannot hold
// any is returned as it is.
func visitNested(ctx context.Context, p *common.Payload, opts AdminVisitOptions, wrapped func(*common.Payload) bool) (*common.Payload, error) {
	if opts.PayloadOptions == nil || opts.PayloadOptions.Visitor == nil {
		return nil, errors.New("visiting nested payloads requires a payload visitor")
	}

	return visitNestedAt(ctx, p, opts, wrapped, 0)
}

// visitNestedAt is visitNested for p found inside depth payload wrappers.
//
// When sealing, a payload of a listed type this proxy cannot see into is
// sealed whole: a WatchWorkflowRequest an older server wrote with fields
// since removed, for one, would otherwise stall replication of the run for
// good. Sealed whole it hides whatever it holds, and the peer opens it back
// to the bytes that were sealed. A wrapper handles its own, below.
func visitNestedAt(ctx context.Context, p *common.Payload, opts AdminVisitOptions, wrapped func(*common.Payload) bool, depth int) (*common.Payload, error) {
	out, err := visitNestedMessage(ctx, p, opts, wrapped, depth)
	var decodeErr *nestedDecodeError
	if wrapped != nil && !isWrapperPayload(p) && errors.As(err, &decodeErr) {
		return visitWhole(ctx, opts, p, undecodable)
	}

	return out, err
}

// isWrapperPayload reports whether p claims to be a Payload or Payloads.
func isWrapperPayload(p *common.Payload) bool {
	name := protoreflect.FullName(p.GetMetadata()[converter.MetadataMessageType])
	return name == payloadName || name == payloadsName
}

// visitNestedMessage is visitNestedAt before an undecodable payload is sealed
// whole.
func visitNestedMessage(ctx context.Context, p *common.Payload, opts AdminVisitOptions, wrapped func(*common.Payload) bool, depth int) (*common.Payload, error) {
	var (
		unmarshal func([]byte, proto.Message) error
		marshal   func(proto.Message) ([]byte, error)
	)
	switch enc := string(p.GetMetadata()[converter.MetadataEncoding]); enc {
	case converter.MetadataEncodingProto:
		unmarshal, marshal = proto.Unmarshal, proto.Marshal
	case converter.MetadataEncodingProtoJSON:
		unmarshal, marshal = protojson.Unmarshal, protojson.Marshal
	default:
		return p, nil
	}

	name := protoreflect.FullName(p.GetMetadata()[converter.MetadataMessageType])
	if name == "" {
		return nil, decodeErr("unknown_message_type", fmt.Errorf("nested payload encoded as proto has no %s metadata", converter.MetadataMessageType))
	}
	mt, err := protoregistry.GlobalTypes.FindMessageByName(name)
	if err != nil {
		return nil, decodeErr("unknown_message_type", fmt.Errorf("nested payload message type %s: %w", name, err))
	}

	// When sealing, a wrapper this proxy cannot see through is sealed whole: it
	// is no listed type, so it is no error either, which would let anyone who
	// can signal a system run stall replication with one.
	isWrapper := name == payloadName || name == payloadsName
	if isWrapper && wrapped != nil && depth >= maxWrapperDepth {
		return visitWhole(ctx, opts, p, unlistedReason(p))
	}

	msg := mt.New().Interface()
	if err := unmarshal(p.GetData(), msg); err != nil {
		if isWrapper && wrapped != nil {
			return visitWhole(ctx, opts, p, unlistedReason(p))
		}
		return nil, decodeErr("decode_failed", fmt.Errorf("decode nested payload %s: %w", name, err))
	}
	// protojson already refuses fields it does not know. The binary decoder
	// keeps them as raw bytes, where a payload would cross unvisited.
	if hasUnknownFields(msg.ProtoReflect()) {
		if isWrapper && wrapped != nil {
			return visitWhole(ctx, opts, p, unlistedReason(p))
		}
		return nil, decodeErr("unknown_fields", fmt.Errorf("nested payload %s has fields this proxy's protos do not know; the proxy's server protos must be at least as new as the servers on both sides", name))
	}

	if isWrapper {
		changed, err := visitWrapper(ctx, msg, opts, wrapped, depth)
		if err != nil {
			return nil, err
		}
		if changed == nil {
			return p, nil
		}
		return reencode(p, changed, marshal)
	}

	var visited atomic.Bool
	visitor := opts.PayloadOptions.Visitor
	payloadOpts := *opts.PayloadOptions
	payloadOpts.Visitor = func(vctx *proxy.VisitPayloadsContext, in []*common.Payload) ([]*common.Payload, error) {
		visited.Store(true)
		return visitor(vctx, in)
	}
	opts.PayloadOptions = &payloadOpts

	switch {
	case strings.HasPrefix(string(name), "temporal.api."):
		err = visitPublic(ctx, opts, msg)
	case nestedRoots[string(name)]:
		err = visitAdminPayloads(ctx, msg, opts)
	case canHoldPayload(mt.Descriptor()):
		return nil, decodeErr("uncovered_type", fmt.Errorf("nested payload %s can hold payloads, but no visitor covers it", name))
	}
	if err != nil {
		return nil, err
	}
	if !visited.Load() {
		return p, nil
	}

	return reencode(p, msg, marshal)
}

// maxWrapperDepth bounds how many payload wrappers visitNested looks through.
const maxWrapperDepth = 8

// visitWrapper visits what msg, a Payload or Payloads found at depth, wraps.
// The SDK wraps values such as a MutableSideEffect result this way, so the
// wrapper says nothing about whose data is inside: each wrapped payload is
// visited as a nested payload of its own. Only one wrapped rejects is handed
// straight to the visitor, whole, and with wrapped nil, one that is sealed.
// It returns the message to re-encode, or nil
// when nothing inside changed.
func visitWrapper(ctx context.Context, msg proto.Message, opts AdminVisitOptions, wrapped func(*common.Payload) bool, depth int) (proto.Message, error) {
	if depth >= maxWrapperDepth {
		return nil, decodeErr("wrapper", fmt.Errorf("nested payload wrappers nested too deep: more than %d", maxWrapperDepth))
	}

	changed := false
	visit := func(in *common.Payload) (*common.Payload, error) {
		var (
			out *common.Payload
			err error
		)
		switch {
		case wrapped != nil && !wrapped(in), wrapped == nil && isSealed(in):
			out, err = visitWhole(ctx, opts, in, unlistedReason(in))
		default:
			out, err = visitNestedAt(ctx, in, opts, wrapped, depth+1)
		}
		if err != nil {
			return nil, err
		}
		changed = changed || out != in
		return out, nil
	}

	switch m := msg.(type) {
	case *common.Payload:
		out, err := visit(m)
		if err != nil || !changed {
			return nil, err
		}
		return out, nil
	case *common.Payloads:
		for i, in := range m.GetPayloads() {
			out, err := visit(in)
			if err != nil {
				return nil, err
			}
			m.Payloads[i] = out
		}
		if !changed {
			return nil, nil
		}
		return m, nil
	default:
		return nil, decodeErr("wrapper", fmt.Errorf("nested payload wrapper of unexpected type %T", msg))
	}
}

// visitWhole hands p alone to the visitor, to be sealed or opened whole, and
// tells opts.sealedWhole, if set, why. A wrapper is no parent the visitor
// knows, so none is given.
func visitWhole(ctx context.Context, opts AdminVisitOptions, p *common.Payload, reason string) (*common.Payload, error) {
	if opts.sealedWhole != nil {
		opts.sealedWhole(p, reason)
	}

	return visitOne(opts.PayloadOptions, &proxy.VisitPayloadsContext{Context: ctx, SinglePayloadRequired: true}, p)
}

// nestedDecodeError is a nested payload visitNested could not see into: its
// message type is missing or unknown, it does not decode cleanly, or no
// visitor covers it. Sealing seals one whole, since it could hide a customer
// payload. Opening has nothing to keep secret and passes the payload on.
type nestedDecodeError struct {
	// reason is a short label for metrics.
	reason string
	err    error
}

func decodeErr(reason string, err error) error { return &nestedDecodeError{reason: reason, err: err} }

func (e *nestedDecodeError) Error() string { return e.err.Error() }
func (e *nestedDecodeError) Unwrap() error { return e.err }

// hasUnknownFields reports whether m, or any message below it, holds fields
// its descriptor does not name.
func hasUnknownFields(m protoreflect.Message) bool {
	if len(m.GetUnknown()) > 0 {
		return true
	}

	found := false
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsMap():
			if fd.MapValue().Message() != nil {
				v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
					found = hasUnknownFields(mv.Message())
					return !found
				})
			}
		case fd.IsList():
			if fd.Message() != nil {
				for i := range v.List().Len() {
					if found = hasUnknownFields(v.List().Get(i).Message()); found {
						break
					}
				}
			}
		case fd.Message() != nil:
			found = hasUnknownFields(v.Message())
		}
		return !found
	})

	return found
}

// reencode returns a copy of p, with the same metadata, holding msg encoded
// by marshal.
func reencode(p *common.Payload, msg proto.Message, marshal func(proto.Message) ([]byte, error)) (*common.Payload, error) {
	data, err := marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("encode nested payload %s: %w", msg.ProtoReflect().Descriptor().FullName(), err)
	}

	out := proto.Clone(p).(*common.Payload)
	out.Data = data
	return out, nil
}

// holdsPayload caches canHoldPayload answers by message name.
var holdsPayload sync.Map

// canHoldPayload reports whether a message of type md can contain a Payload or
// Payloads anywhere below it, through fields, lists, map values, and oneofs.
// An Any counts, since it can hold anything.
func canHoldPayload(md protoreflect.MessageDescriptor) bool {
	if v, ok := holdsPayload.Load(md.FullName()); ok {
		return v.(bool)
	}
	holds := walkForPayload(md, map[protoreflect.FullName]bool{})
	holdsPayload.Store(md.FullName(), holds)
	return holds
}

// walkForPayload does the walk for canHoldPayload. A message seen earlier in
// the same walk was either still being explored or found to hold nothing, and
// either way a second look adds nothing, which also ends cycles. That makes a
// no for anything but the message the walk started at depend on where it
// started, so only canHoldPayload caches answers.
func walkForPayload(md protoreflect.MessageDescriptor, seen map[protoreflect.FullName]bool) bool {
	switch name := md.FullName(); {
	case name == payloadName, name == payloadsName, name == anyName:
		return true
	case seen[name]:
		return false
	}
	seen[md.FullName()] = true

	fields := md.Fields()
	for i := range fields.Len() {
		// A map field's message is its entry, whose value field the walk
		// reaches like any other.
		if m := fields.Get(i).Message(); m != nil && walkForPayload(m, seen) {
			return true
		}
	}
	return false
}
