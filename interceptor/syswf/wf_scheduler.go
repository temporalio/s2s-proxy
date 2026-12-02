package syswf

import (
	"fmt"

	"go.temporal.io/api/common/v1"
	schedulepb "go.temporal.io/api/schedule/v1"
	schedspb "go.temporal.io/server/api/schedule/v1"
	"go.temporal.io/server/common/primitives"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	metadataEncoding    = "encoding"
	metadataMessageType = "messageType"
	encodingJSON        = "json/protobuf"
	encodingBinary      = "binary/protobuf"
)

// scheduler is the workflow behind a schedule. It reads its own messages out of
// its payloads, so a payload is not sealed whole: it is decoded, and only the
// user data inside it is sealed. The rest stays readable.
//
// A payload that holds a message this file does not list is an error, so a
// message that gained user data is never sent in the clear.
type scheduler struct{}

func (scheduler) Name() string { return "scheduler" }

func (scheduler) Match(info ExecutionInfo) bool {
	return matchesRun(info, primitives.ScheduleWorkflowIDPrefix,
		kind{"temporal-sys-scheduler-workflow", "TemporalScheduler"},
		kind{"temporal-sys-dummy-workflow", "TemporalSchedulerSentinel"})
}

// schedulerMessage is a message type a scheduler payload may hold.
type schedulerMessage struct {
	new func() proto.Message
	// userData returns the parts of a message that hold user data. A message
	// with none leaves it nil.
	userData func(proto.Message) []*common.Payloads
}

// schedulerMessages is every message type a scheduler payload may hold, by the
// name its payload carries.
var schedulerMessages = map[string]schedulerMessage{
	"temporal.server.api.schedule.v1.StartScheduleArgs": {
		new: func() proto.Message { return &schedspb.StartScheduleArgs{} },
		userData: func(m proto.Message) []*common.Payloads {
			args := m.(*schedspb.StartScheduleArgs)
			return append(actionData(args.GetSchedule()), args.GetState().GetLastCompletionResult())
		},
	},
	"temporal.server.api.schedule.v1.FullUpdateRequest": {
		new: func() proto.Message { return &schedspb.FullUpdateRequest{} },
		userData: func(m proto.Message) []*common.Payloads {
			return actionData(m.(*schedspb.FullUpdateRequest).GetSchedule())
		},
	},
	"temporal.server.api.schedule.v1.StartWorkflowRequest": {
		new: func() proto.Message { return &schedspb.StartWorkflowRequest{} },
		userData: func(m proto.Message) []*common.Payloads {
			return []*common.Payloads{m.(*schedspb.StartWorkflowRequest).GetRequest().GetInput()}
		},
	},
	"temporal.server.api.schedule.v1.WatchWorkflowResponse": {
		new: func() proto.Message { return &schedspb.WatchWorkflowResponse{} },
		userData: func(m proto.Message) []*common.Payloads {
			return []*common.Payloads{m.(*schedspb.WatchWorkflowResponse).GetResult()}
		},
	},
	"temporal.server.api.schedule.v1.StartWorkflowResponse":    {new: func() proto.Message { return &schedspb.StartWorkflowResponse{} }},
	"temporal.server.api.schedule.v1.WatchWorkflowRequest":     {new: func() proto.Message { return &schedspb.WatchWorkflowRequest{} }},
	"temporal.server.api.schedule.v1.CancelWorkflowRequest":    {new: func() proto.Message { return &schedspb.CancelWorkflowRequest{} }},
	"temporal.server.api.schedule.v1.TerminateWorkflowRequest": {new: func() proto.Message { return &schedspb.TerminateWorkflowRequest{} }},
	"temporal.api.schedule.v1.SchedulePatch":                   {new: func() proto.Message { return &schedulepb.SchedulePatch{} }},
}

// actionData returns the user data of the workflow a schedule starts.
func actionData(s *schedulepb.Schedule) []*common.Payloads {
	return []*common.Payloads{s.GetAction().GetStartWorkflow().GetInput()}
}

func (scheduler) Payload(p Payload) error {
	encoding := string(p.Payload.GetMetadata()[metadataEncoding])
	if encoding != encodingJSON && encoding != encodingBinary {
		// Not a message but a value the scheduler keeps for itself, such as a
		// time. Opening still opens it, for a payload a peer sealed whole.
		return leaveAsIs(p)
	}

	name := string(p.Payload.GetMetadata()[metadataMessageType])
	known, ok := schedulerMessages[name]
	if !ok {
		return fmt.Errorf("scheduler payload holds an unknown message type %q", name)
	}

	m := known.new()
	if err := unmarshal(encoding, p.Payload.GetData(), m); err != nil {
		return fmt.Errorf("decode scheduler payload %q: %w", name, err)
	}

	if known.userData != nil {
		for _, data := range known.userData(m) {
			if data == nil {
				continue
			}
			if err := p.Visit(data); err != nil {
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
	if encoding == encodingJSON {
		return protojson.Unmarshal(data, m)
	}

	return proto.Unmarshal(data, m)
}

func marshal(encoding string, m proto.Message) ([]byte, error) {
	if encoding == encodingJSON {
		return protojson.Marshal(m)
	}

	return proto.Marshal(m)
}
