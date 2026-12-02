package syswf

import (
	schedulepb "go.temporal.io/api/schedule/v1"
	schedspb "go.temporal.io/server/api/schedule/v1"
	"go.temporal.io/server/common/primitives"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// scheduler is the workflow behind a schedule. Everything it holds is sealed except
// what its worker decodes, and the Readable positions and the readable paths in
// schedulerMessages are all of that.
//
// What its worker decodes, in service/worker/scheduler/workflow.go of the server at
// the version in go.mod:
//   - its own ScheduleInfo memo field (1235, 1281);
//   - the tweakables, which it records with MutableSideEffect (1328), and the
//     other markers the SDK writes for its side effects and local activities.
//
// What it only copies on, and so can be sealed: the action's input, memo, headers
// and user metadata, the last completion result and the continued failure
// (943-953, 1499-1531). The watched workflow's failure message is read once, to
// write a note when a schedule pauses on failure (932), which then holds
// "Encoded failure" in place of the message.
//
// A payload that holds a message this file does not list is an error. See
// [Policy.Payload]. Each message is linked to its definition in README.md.
var scheduler = &Policy{
	Name:     "scheduler",
	Prefix:   primitives.ScheduleWorkflowIDPrefix,
	Messages: schedulerMessages,
	Opaque: map[protoreflect.FullName]string{
		"temporal.api.schedule.v1.ScheduleSpec.timezone_data": "an IANA time zone database the customer names a zone from, which the worker reads to compute fire times",
		"temporal.api.common.v1.Callback.Internal.data":       "set only on completion callbacks, which the scheduler never asks for when it starts a workflow",
	},
	Readable: []Readable{
		sdkMarkers,
		{
			Parent: "temporal.api.common.v1.Memo",
			Key:    "ScheduleInfo",
			Why:    "decoded by the worker to keep the schedule's list info up to date (workflow.go:1235, 1281)",
		},
	},
}

// schedulerMessages is every message type a scheduler payload may hold, by the
// name its payload carries.
var schedulerMessages = messages{
	"temporal.server.api.schedule.v1.StartScheduleArgs":        {new: func() proto.Message { return &schedspb.StartScheduleArgs{} }},
	"temporal.server.api.schedule.v1.FullUpdateRequest":        {new: func() proto.Message { return &schedspb.FullUpdateRequest{} }},
	"temporal.server.api.schedule.v1.StartWorkflowRequest":     {new: func() proto.Message { return &schedspb.StartWorkflowRequest{} }},
	"temporal.server.api.schedule.v1.WatchWorkflowResponse":    {new: func() proto.Message { return &schedspb.WatchWorkflowResponse{} }},
	"temporal.server.api.schedule.v1.StartWorkflowResponse":    {new: func() proto.Message { return &schedspb.StartWorkflowResponse{} }},
	"temporal.server.api.schedule.v1.WatchWorkflowRequest":     {new: func() proto.Message { return &schedspb.WatchWorkflowRequest{} }},
	"temporal.server.api.schedule.v1.CancelWorkflowRequest":    {new: func() proto.Message { return &schedspb.CancelWorkflowRequest{} }},
	"temporal.server.api.schedule.v1.TerminateWorkflowRequest": {new: func() proto.Message { return &schedspb.TerminateWorkflowRequest{} }},
	"temporal.api.schedule.v1.SchedulePatch":                   {new: func() proto.Message { return &schedulepb.SchedulePatch{} }},

	// The scheduler caches its next fire times in a marker, which its worker reads back.
	"temporal.server.api.schedule.v1.NextTimeCache": {new: func() proto.Message { return &schedspb.NextTimeCache{} }},

	// The SDK's wrapper of a side effect's value. See payloadsWrapper.
	payloadsWrapperName: payloadsWrapper,
}
