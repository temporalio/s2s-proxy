package syswf

import (
	"errors"
	"fmt"
	"sync"

	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/failure/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/anypb"
)

// Sealer is the encryptor's work, handed to a policy to apply to whatever it decides to seal.
//
// The proxy library's own walker only reaches the messages of the public API, and reaches nothing in a
// server-internal one such as a schedule's. A policy therefore walks its messages itself, by their
// descriptors, and calls these on what it finds. Every field is reached, so a field added to a proto is
// sealed without anyone listing it.
type Sealer struct {
	// Open is set when payloads are being opened rather than sealed.
	Open bool
	// Payloads seals or opens payloads, returning one for each it was given.
	Payloads func(ps []*common.Payload) ([]*common.Payload, error)
	// Failures seals or opens a failure and its causes. Nil leaves failures as they are.
	Failures func(f *failure.Failure) error
	// opaque is the policy's list of bytes fields that hold no user data. Any other bytes field with
	// something in it stops the walk, since it could hold a serialized payload the walk cannot see.
	opaque map[protoreflect.FullName]string

	// Sealed reports whether a payload is sealed. It is how sealing is checked: after it, any payload
	// that was not listed as readable has to be sealed, or the message fails. Nil when opening.
	Sealed func(*common.Payload) bool
}

// message seals or opens every payload and failure in m, search attributes aside.
func (s Sealer) message(m proto.Message) error {
	// Failures are encoded before their payloads are sealed, and restored after they are opened.
	if s.Open {
		if err := s.walk(m.ProtoReflect(), s.Payloads, nil); err != nil {
			return err
		}

		return s.walk(m.ProtoReflect(), nil, s.Failures)
	}

	if err := s.walk(m.ProtoReflect(), nil, s.Failures); err != nil {
		return err
	}

	return s.walk(m.ProtoReflect(), s.Payloads, nil)
}

// payload seals or opens one payload in place.
func (s Sealer) payload(p *common.Payload) error {
	out, err := s.Payloads([]*common.Payload{p})
	if err != nil {
		return err
	}
	if len(out) != 1 {
		return fmt.Errorf("sealing one payload gave %d", len(out))
	}

	// The encryptor hands back a new payload, which has to be put where the old one was.
	if out[0] != p {
		proto.Reset(p)
		proto.Merge(p, out[0])
	}

	return nil
}

// requireSealed returns an error if m holds a payload that is not sealed. It is a second look at the
// result, which is what stops a mistake in the first from becoming a leak. Opening has nothing to check.
func (s Sealer) requireSealed(m proto.Message) error {
	if s.Open || s.Sealed == nil {
		return nil
	}

	var readable int
	err := s.walk(m.ProtoReflect(), func(ps []*common.Payload) ([]*common.Payload, error) {
		for _, p := range ps {
			if !s.Sealed(p) {
				readable++
			}
		}

		return ps, nil
	}, nil)
	if err != nil {
		return err
	}
	if readable > 0 {
		return fmt.Errorf("sealing left %d payload(s) readable", readable)
	}

	return nil
}

// walk applies payloads to every payload group, and failures to every failure, reachable in m.
func (s Sealer) walk(m protoreflect.Message, payloads func([]*common.Payload) ([]*common.Payload, error), failures func(*failure.Failure) error) error {
	switch v := m.Interface().(type) {
	case *common.Payload:
		if payloads == nil {
			return nil
		}

		out, err := payloads([]*common.Payload{v})
		if err != nil {
			return err
		}
		if len(out) != 1 {
			return fmt.Errorf("sealing one payload gave %d", len(out))
		}
		if out[0] != v {
			proto.Reset(v)
			proto.Merge(v, out[0])
		}

		return nil

	case *common.Payloads:
		if payloads == nil || len(v.GetPayloads()) == 0 {
			return nil
		}

		out, err := payloads(v.Payloads)
		if err != nil {
			return err
		}
		if len(out) != len(v.Payloads) {
			return fmt.Errorf("sealing %d payloads gave %d", len(v.Payloads), len(out))
		}
		v.Payloads = out

		return nil

	case *failure.Failure:
		if failures != nil {
			// The failure visitor covers the causes. The payloads a failure holds are sealed on the other pass.
			return failures(v)
		}

	case *common.SearchAttributes:
		// The server indexes these, so they stay readable on every workflow.
		return nil

	case *anypb.Any:
		// An Any can hold anything, and this cannot open it to look.
		return errors.New("a message holds an Any, which cannot be searched for user data")
	}

	var err error
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.Kind() == protoreflect.BytesKind && !fd.IsMap() && !s.opaqueAllowed(fd, v) {
			err = fmt.Errorf("%s holds bytes, which could be a payload this cannot see into, and no policy says it holds none", fd.FullName())
			return false
		}

		switch {
		case fd.IsMap():
			if fd.MapValue().Kind() != protoreflect.MessageKind {
				return true
			}
			v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
				err = s.walk(mv.Message(), payloads, failures)
				return err == nil
			})
		case fd.IsList():
			if fd.Kind() != protoreflect.MessageKind {
				return true
			}
			for i := 0; i < v.List().Len() && err == nil; i++ {
				err = s.walk(v.List().Get(i).Message(), payloads, failures)
			}
		case fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind:
			err = s.walk(v.Message(), payloads, failures)
		}

		return err == nil
	})

	return err
}

// opaqueAllowed reports whether a bytes field with value v is empty or listed as holding no user data.
func (s Sealer) opaqueAllowed(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
	if _, listed := s.opaque[fd.FullName()]; listed {
		return true
	}
	if fd.IsList() {
		return v.List().Len() == 0
	}

	return len(v.Bytes()) == 0
}

var (
	payloadNames = map[protoreflect.FullName]bool{
		(&common.Payload{}).ProtoReflect().Descriptor().FullName():  true,
		(&common.Payloads{}).ProtoReflect().Descriptor().FullName(): true,
		(&failure.Failure{}).ProtoReflect().Descriptor().FullName(): true,
		(&anypb.Any{}).ProtoReflect().Descriptor().FullName():       true,
	}

	holdsMemo sync.Map
)

// holdsData reports whether a message of type md can hold a payload or a failure,
// directly or through any field. An Any counts, since it can hold anything. A
// message that cannot has nothing to seal.
func holdsData(md protoreflect.MessageDescriptor) bool {
	return holdsDataVisiting(md, map[protoreflect.FullName]bool{})
}

func holdsDataVisiting(md protoreflect.MessageDescriptor, visiting map[protoreflect.FullName]bool) bool {
	name := md.FullName()
	if payloadNames[name] {
		return true
	}
	if known, ok := holdsMemo.Load(name); ok {
		return known.(bool)
	}
	if visiting[name] {
		// A cycle adds nothing the first visit has not already found.
		return false
	}
	visiting[name] = true

	found := false
	fields := md.Fields()
	for i := 0; i < fields.Len() && !found; i++ {
		fd := fields.Get(i)
		if fd.IsMap() {
			fd = fd.MapValue()
		}
		if fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind {
			found = holdsDataVisiting(fd.Message(), visiting)
		}
	}

	delete(visiting, name)
	if found || len(visiting) == 0 {
		// A negative answer reached inside a cycle may be wrong, so only a complete walk is kept.
		holdsMemo.Store(name, found)
	}
	return found
}
