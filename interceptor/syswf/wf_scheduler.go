package syswf

import (
	"go.temporal.io/api/common/v1"
	schedulepb "go.temporal.io/api/schedule/v1"
	schedspb "go.temporal.io/server/api/schedule/v1"
	"go.temporal.io/server/common/primitives"
	"google.golang.org/protobuf/proto"
)

// scheduler is the workflow behind a schedule. It reads its own messages out of
// its payloads, so a payload is not sealed whole: it is decoded, and only the
// user data inside it is sealed. The rest stays readable.
//
// What its worker reads, in service/worker/scheduler/workflow.go of the server at
// the version in go.mod: it decodes its own ScheduleInfo memo (around line 1235)
// and its tweakables (1328), both non-proto and so left readable. It copies the
// action's input, memo and headers, the last completion result and the continued
// failure into the start request without decoding them (943-951, 1499-1530). Only
// the input and the result are sealed here. The rest is left as it is.
//
// A payload that holds a message this file does not list is an error. See
// [messages.payload]. Each message is linked to its definition in README.md.
var scheduler = &Policy{
	Name:     "scheduler",
	Prefix:   primitives.ScheduleWorkflowIDPrefix,
	Messages: schedulerMessages,
}

// schedulerMessages is every message type a scheduler payload may hold, by the
// name its payload carries.
var schedulerMessages = messages{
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

	// The scheduler caches its next fire times in a marker, which its worker reads back.
	"temporal.server.api.schedule.v1.NextTimeCache": {new: func() proto.Message { return &schedspb.NextTimeCache{} }},
	// The SDK wraps the value of a MutableSideEffect marker in a bare Payloads. For the scheduler that
	// is its tweakables, which its worker decodes on every replay, so they stay readable. Nothing the
	// user supplied travels this way.
	"temporal.api.common.v1.Payloads": {new: func() proto.Message { return &common.Payloads{} }},
}

// actionData returns the user data of the workflow a schedule starts.
func actionData(s *schedulepb.Schedule) []*common.Payloads {
	return []*common.Payloads{s.GetAction().GetStartWorkflow().GetInput()}
}
