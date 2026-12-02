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
// and its tweakables (1328), and reads a watched workflow's failure message when
// the schedule pauses on failure (932). It copies the action (input, memo,
// header, user metadata), the last completion result and the continued failure
// into the start request without decoding them (943-951, 1499-1530), so those are
// sealed. A failure's message and stack trace are left as they are: sealing a
// payload never touches them, and the worker reads the message.
//
// The schedule's own memo is the user's, apart from ScheduleInfo, so every other
// entry is sealed whole.
//
// A payload that holds a message this file does not list is an error. See
// [messages.payload]. Each message is linked to its definition in README.md.
var scheduler = &Policy{
	Name:       "scheduler",
	Prefix:     primitives.ScheduleWorkflowIDPrefix,
	Messages:   schedulerMessages,
	UserMemo:   true,
	ServerMemo: map[string]bool{scheduleInfoMemoKey: true},
}

// scheduleInfoMemoKey is the scheduler's memo entry the server reads to list
// schedules (scheduler.MemoFieldInfo in the server).
const scheduleInfoMemoKey = "ScheduleInfo"

// schedulerMessages is every message type a scheduler payload may hold, by the
// name its payload carries.
var schedulerMessages = messages{
	"temporal.server.api.schedule.v1.StartScheduleArgs": {
		new: func() proto.Message { return &schedspb.StartScheduleArgs{} },
		userData: func(m proto.Message) []proto.Message {
			args := m.(*schedspb.StartScheduleArgs)
			return []proto.Message{
				args.GetSchedule().GetAction(),
				args.GetState().GetLastCompletionResult(),
				args.GetState().GetContinuedFailure(),
			}
		},
	},
	"temporal.server.api.schedule.v1.FullUpdateRequest": {
		new: func() proto.Message { return &schedspb.FullUpdateRequest{} },
		userData: func(m proto.Message) []proto.Message {
			return []proto.Message{m.(*schedspb.FullUpdateRequest).GetSchedule().GetAction()}
		},
	},
	"temporal.server.api.schedule.v1.StartWorkflowRequest": {
		new: func() proto.Message { return &schedspb.StartWorkflowRequest{} },
		userData: func(m proto.Message) []proto.Message {
			return []proto.Message{m.(*schedspb.StartWorkflowRequest).GetRequest()}
		},
	},
	"temporal.server.api.schedule.v1.WatchWorkflowResponse": {
		new: func() proto.Message { return &schedspb.WatchWorkflowResponse{} },
		userData: func(m proto.Message) []proto.Message {
			res := m.(*schedspb.WatchWorkflowResponse)
			return []proto.Message{res.GetResult(), res.GetFailure()}
		},
	},
	"temporal.server.api.schedule.v1.StartWorkflowResponse":    {new: func() proto.Message { return &schedspb.StartWorkflowResponse{} }},
	"temporal.server.api.schedule.v1.WatchWorkflowRequest":     {new: func() proto.Message { return &schedspb.WatchWorkflowRequest{} }},
	"temporal.server.api.schedule.v1.CancelWorkflowRequest":    {new: func() proto.Message { return &schedspb.CancelWorkflowRequest{} }},
	"temporal.server.api.schedule.v1.TerminateWorkflowRequest": {new: func() proto.Message { return &schedspb.TerminateWorkflowRequest{} }},
	"temporal.api.schedule.v1.SchedulePatch":                   {new: func() proto.Message { return &schedulepb.SchedulePatch{} }},

	// The scheduler caches its next fire times in a marker, which its worker reads back.
	"temporal.server.api.schedule.v1.NextTimeCache": {new: func() proto.Message { return &schedspb.NextTimeCache{} }},
	// A bare Payloads is how the SDK stores a side effect's result, such as the
	// scheduler's tweakables, which its worker decodes on every replay. A
	// workflow result and the last completion result never come bare: they come
	// inside WatchWorkflowResponse and StartScheduleArgs.
	"temporal.api.common.v1.Payloads": {new: func() proto.Message { return &common.Payloads{} }},
}
