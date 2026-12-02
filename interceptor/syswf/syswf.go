// Package syswf says how the payloads of the workflows the server owns are
// sealed. Each known type is a Policy declared in its own wf_*.go file, and For
// picks the one that claims an execution by its workflow ID. See README.md.
//
// It fails closed. A workflow ID in the server's own ID space that no policy
// claims is an error, so nothing is sent for it. An ordinary execution has no
// policy and is sealed whole by the caller.
package syswf

import (
	"fmt"
	"strings"

	"go.temporal.io/api/common/v1"
	"go.temporal.io/server/common/primitives"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// systemWorkflowPrefix starts the workflow ID of everything the server owns.
const systemWorkflowPrefix = "temporal-sys-"

type (
	// Policy is how one known type of system workflow is sealed. Each is a
	// declaration in its own wf_*.go file.
	//
	// Everything a policy's workflow holds is sealed, user data and the rest,
	// except what the policy lists as Readable. A payload or failure nobody listed
	// is sealed, so a field forgotten here makes a replay fail loudly instead of
	// leaving customer data in the clear.
	Policy struct {
		// Name labels the policy in errors, logs and metrics.
		Name string
		// Namespace limits the policy to one namespace ID. Empty is any.
		Namespace string
		// Prefix is the start of the workflow IDs the policy claims. It must not
		// be empty.
		Prefix string
		// Messages is every message type the workflow's payloads may hold. Each is
		// decoded and sealed in full, bar what it lists as readable. A payload
		// naming another is an error. Nil leaves everything the workflow holds as
		// it is, which only a workflow that never replicates should do.
		Messages messages
		// Readable is every position whose payloads the workflow's worker decodes,
		// and which therefore stay readable. The worker has no codec.
		Readable []Readable
		// Opaque lists the bytes and Any fields in Messages that hold no user data,
		// each with why. The walk cannot look inside one, so a test refuses any not
		// listed: it could hold a serialized payload that would go out unsealed.
		Opaque map[protoreflect.FullName]string
	}

	// Readable is a position in an execution's history whose payloads stay
	// readable because the system worker decodes them. It names where a payload
	// that is not a proto message sits. A proto message is sealed through its
	// table entry instead, whatever position it is in.
	Readable struct {
		// Parent is the full name of the message holding the payloads, such as
		// temporal.api.common.v1.Memo.
		Parent protoreflect.FullName
		// Key narrows it to one key of a map in Parent, such as a memo field.
		// Empty is every payload in Parent.
		Key string
		// Why says what reads it, citing the server source.
		Why string
	}

	// Payload is one payload of a matching execution.
	Payload struct {
		// Parent is the message holding the payload, when it is a public API message.
		Parent proto.Message
		// Payload is changed in place.
		Payload *common.Payload
		// Sealer does the sealing, or the opening.
		Sealer
	}

	// ExecutionInfo is what is known about the execution a payload belongs to.
	ExecutionInfo struct {
		NamespaceID string
		WorkflowID  string
	}
)

// sdkMarkers is the position of the values the SDK records for a workflow's side effects, patches and local
// activities. Its worker replays them from history, so every policy lists it.
var sdkMarkers = Readable{
	Parent: "temporal.api.history.v1.MarkerRecordedEventAttributes",
	Why:    "the SDK's markers for side effects and local activities, replayed by the worker",
}

// policies is every known type. Adding a type means adding a wf_*.go file and a
// line here. A workflow is claimed by the first policy that matches.
var policies = []*Policy{
	systemWorkflowNamespace,
	scheduler,
	workerDeployment,
}

// For returns the policy for the execution described by info, or nil for an
// ordinary execution. A workflow ID in the server's own ID space that no policy
// claims is an error, and so is any workflow in the system namespace that none
// does.
func For(info ExecutionInfo) (*Policy, error) {
	for _, p := range policies {
		if p.matches(info) {
			return p, nil
		}
	}

	if info.NamespaceID == primitives.SystemNamespaceID {
		return nil, fmt.Errorf("no encryption policy for workflow %q in the system namespace", info.WorkflowID)
	}

	if strings.HasPrefix(info.WorkflowID, systemWorkflowPrefix) {
		return nil, fmt.Errorf("no encryption policy for system workflow %q in namespace %q", info.WorkflowID, info.NamespaceID)
	}

	return nil, nil
}

func (p *Policy) matches(info ExecutionInfo) bool {
	return (p.Namespace == "" || p.Namespace == info.NamespaceID) && strings.HasPrefix(info.WorkflowID, p.Prefix)
}

// LeavesFailures reports whether the policy leaves the failures of its workflows
// as they are.
func (p *Policy) LeavesFailures() bool { return p.Messages == nil }

// Payload seals or opens one payload of a workflow the policy claims.
//
// A payload that is a proto message is decoded, and what it holds is sealed in
// full unless its table entry says the worker decodes it. Any other payload is sealed
// whole unless a Readable position says its worker decodes it. A message the
// table does not list is an error, and so is one that does not decode, which a
// message newer than this proxy knows would not.
func (p *Policy) Payload(pl Payload) error {
	if p.Messages == nil {
		return pl.leaveAsIs()
	}

	pl.opaque = p.Opaque

	meta := pl.Payload.GetMetadata()
	codec, isMessage := codecs[string(meta[metadataEncoding])]
	if !isMessage {
		if p.readable(pl.Parent, pl.Payload) {
			return pl.leaveAsIs()
		}

		return pl.sealWhole()
	}

	name := string(meta[metadataMessageType])
	msg, ok := p.Messages[name]
	if !ok {
		return fmt.Errorf("unknown message type %q", name)
	}

	m := msg.new()
	if msg.readable || !holdsData(m.ProtoReflect().Descriptor()) {
		return nil
	}
	if err := codec.unmarshal(pl.Payload.GetData(), m); err != nil {
		return fmt.Errorf("decode %q: %w", name, err)
	}

	before := proto.Clone(m)
	if err := pl.message(m); err != nil {
		return err
	}
	if err := pl.requireSealed(m); err != nil {
		return err
	}
	if proto.Equal(before, m) {
		// Nothing to seal or open in it. Its bytes stay as they came.
		return nil
	}

	data, err := codec.marshal(m)
	if err != nil {
		return fmt.Errorf("encode %q: %w", name, err)
	}

	pl.Payload.Data = data
	return nil
}

// readable reports whether the policy lists the position of payload in parent.
func (p *Policy) readable(parent proto.Message, payload *common.Payload) bool {
	if parent == nil {
		return false
	}

	name := parent.ProtoReflect().Descriptor().FullName()
	for _, r := range p.Readable {
		if r.Parent != name {
			continue
		}
		if r.Key == "" || keyOf(parent, payload) == r.Key {
			return true
		}
	}

	return false
}

// leaveAsIs leaves the payload as it is when sealing. Opening still opens it, so a payload a peer
// sealed whole is not left sealed.
func (p Payload) leaveAsIs() error {
	if !p.Open {
		return nil
	}

	return p.payload(p.Payload)
}

// sealWhole seals the payload as it is, or opens it, and then checks it was.
func (p Payload) sealWhole() error {
	if err := p.payload(p.Payload); err != nil {
		return err
	}

	return p.requireSealed(&common.Payloads{Payloads: []*common.Payload{p.Payload}})
}

// keyOf returns the key under which payload sits in a map field of parent, or "".
func keyOf(parent proto.Message, payload *common.Payload) string {
	var key string

	parent.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if !fd.IsMap() || fd.MapValue().Kind() != protoreflect.MessageKind {
			return true
		}

		v.Map().Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
			switch held := mv.Message().Interface().(type) {
			case *common.Payload:
				if held == payload {
					key = k.String()
				}
			case *common.Payloads:
				for _, p := range held.GetPayloads() {
					if p == payload {
						key = k.String()
					}
				}
			}
			return key == ""
		})

		return key == ""
	})

	return key
}
