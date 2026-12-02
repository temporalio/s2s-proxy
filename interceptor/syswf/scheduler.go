package syswf

import (
	"errors"
	"fmt"

	"go.temporal.io/api/common/v1"
	schedulepb "go.temporal.io/api/schedule/v1"
	schedspb "go.temporal.io/server/api/schedule/v1"
	"go.temporal.io/server/common/primitives"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	encodingKey       = "encoding"
	messageTypeKey    = "messageType"
	encodingJSON      = "json/protobuf"
	encodingBinary    = "binary/protobuf"
	schedulerWorkflow = "temporal-sys-scheduler-workflow"
	sentinelWorkflow  = "temporal-sys-dummy-workflow"
)

// scheduler is the workflow behind a schedule. The server replays it, and it
// reads its own messages out of its payloads, so a payload is not sealed whole.
// Each is decoded, and only the user data inside it is sealed: what an action
// starts workflows with, and what they return. The rest stays readable.
//
// A payload that holds a message this file does not know is an error, so that a
// message that gained user data is not sent in the clear.
type scheduler struct{}

func (scheduler) Match(info ExecutionInfo) bool {
	return matches(info, primitives.ScheduleWorkflowIDPrefix,
		kind{schedulerWorkflow, "TemporalScheduler"},
		kind{sentinelWorkflow, "TemporalSchedulerSentinel"})
}

// schedulerMessages maps the message type a scheduler payload names to what
// holds user data in it, as the messages to visit. A message with no user data
// has none.
var schedulerMessages = map[string]struct {
	new  func() proto.Message
	data func(proto.Message) []proto.Message
}{
	"temporal.server.api.schedule.v1.StartScheduleArgs": {
		func() proto.Message { return &schedspb.StartScheduleArgs{} },
		func(m proto.Message) []proto.Message {
			args := m.(*schedspb.StartScheduleArgs)
			return []proto.Message{args.GetSchedule(), args.GetState().GetLastCompletionResult()}
		},
	},
	"temporal.server.api.schedule.v1.FullUpdateRequest": {
		func() proto.Message { return &schedspb.FullUpdateRequest{} },
		func(m proto.Message) []proto.Message {
			return []proto.Message{m.(*schedspb.FullUpdateRequest).GetSchedule()}
		},
	},
	"temporal.server.api.schedule.v1.StartWorkflowRequest": {
		func() proto.Message { return &schedspb.StartWorkflowRequest{} },
		func(m proto.Message) []proto.Message {
			return []proto.Message{m.(*schedspb.StartWorkflowRequest).GetRequest()}
		},
	},
	"temporal.server.api.schedule.v1.WatchWorkflowResponse": {
		func() proto.Message { return &schedspb.WatchWorkflowResponse{} },
		func(m proto.Message) []proto.Message {
			return []proto.Message{m.(*schedspb.WatchWorkflowResponse).GetResult()}
		},
	},
	"temporal.server.api.schedule.v1.StartWorkflowResponse":    {new: func() proto.Message { return &schedspb.StartWorkflowResponse{} }},
	"temporal.server.api.schedule.v1.WatchWorkflowRequest":     {new: func() proto.Message { return &schedspb.WatchWorkflowRequest{} }},
	"temporal.server.api.schedule.v1.CancelWorkflowRequest":    {new: func() proto.Message { return &schedspb.CancelWorkflowRequest{} }},
	"temporal.server.api.schedule.v1.TerminateWorkflowRequest": {new: func() proto.Message { return &schedspb.TerminateWorkflowRequest{} }},
	"temporal.api.schedule.v1.SchedulePatch":                   {new: func() proto.Message { return &schedulepb.SchedulePatch{} }},
}

func (scheduler) Payload(p Payload) error {
	meta := p.Payload.GetMetadata()
	encoding := string(meta[encodingKey])
	if encoding != encodingJSON && encoding != encodingBinary {
		// Not a message: times and IDs the scheduler keeps for itself. Opening
		// still tries, for a payload a peer sealed whole.
		if p.Open {
			return p.Visit(&common.Payloads{Payloads: []*common.Payload{p.Payload}})
		}

		return nil
	}

	name := string(meta[messageTypeKey])
	known, ok := schedulerMessages[name]
	if !ok {
		return fmt.Errorf("scheduler payload holds an unknown message type %q", name)
	}

	m := known.new()
	if err := unmarshal(encoding, p.Payload.GetData(), m); err != nil {
		return fmt.Errorf("decode scheduler payload %q: %w", name, err)
	}

	if known.data != nil {
		for _, d := range known.data(m) {
			if d == nil || !d.ProtoReflect().IsValid() {
				continue
			}
			if err := p.Visit(d); err != nil {
				return err
			}
		}
	}

	data, err := marshal(encoding, m)
	if err != nil {
		return fmt.Errorf("encode scheduler payload %q: %w", name, err)
	}

	p.Payload.Data = data
	return nil
}

func unmarshal(encoding string, data []byte, m proto.Message) error {
	switch encoding {
	case encodingJSON:
		return protojson.UnmarshalOptions{DiscardUnknown: false}.Unmarshal(data, m)
	case encodingBinary:
		return proto.Unmarshal(data, m)
	}

	return errors.New("unknown encoding " + encoding)
}

func marshal(encoding string, m proto.Message) ([]byte, error) {
	switch encoding {
	case encodingJSON:
		return protojson.Marshal(m)
	case encodingBinary:
		return proto.Marshal(m)
	}

	return nil, errors.New("unknown encoding " + encoding)
}
