package interceptor

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/failure/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/api/proxy"
	"go.temporal.io/api/taskqueue/v1"
	adminservice "go.temporal.io/server/api/adminservice/v1"
	persistence "go.temporal.io/server/api/persistence/v1"
	replication "go.temporal.io/server/api/replication/v1"
	"go.temporal.io/server/common/persistence/serialization"
	"go.temporal.io/server/service/history/tasks"
	"google.golang.org/protobuf/proto"
)

// testSealer stands in for the encryptor's visitor: it returns a new payload
// for every one it is given, with "sealed:" in front of the data, and counts them.
func testSealer(calls *atomic.Int32) func(*proxy.VisitPayloadsContext, []*common.Payload) ([]*common.Payload, error) {
	return func(_ *proxy.VisitPayloadsContext, in []*common.Payload) ([]*common.Payload, error) {
		out := make([]*common.Payload, len(in))
		for i, p := range in {
			calls.Add(1)
			out[i] = &common.Payload{
				Metadata: map[string][]byte{"encoding": []byte("test/sealed")},
				Data:     append([]byte("sealed:"), p.GetData()...),
			}
		}
		return out, nil
	}
}

func sealOpts(calls *atomic.Int32) AdminVisitOptions {
	return AdminVisitOptions{
		PayloadOptions: &proxy.VisitPayloadsOptions{Visitor: testSealer(calls), SkipSearchAttributes: true},
		Opaque:         func(string, []byte) error { return nil },
	}
}

func TestVisitPayloadInPlace(t *testing.T) {
	t.Run("replaces contents behind the same pointer", func(t *testing.T) {
		var calls atomic.Int32
		p := &common.Payload{Data: []byte("x")}
		held := p

		require.NoError(t, visitPayloadInPlace(context.Background(), sealOpts(&calls), p))
		require.Equal(t, "sealed:x", string(held.GetData()))
		require.Equal(t, "test/sealed", string(held.GetMetadata()["encoding"]))
		require.EqualValues(t, 1, calls.Load())
	})

	t.Run("visitor returning the same pointer leaves it intact", func(t *testing.T) {
		opts := AdminVisitOptions{PayloadOptions: &proxy.VisitPayloadsOptions{
			Visitor: func(_ *proxy.VisitPayloadsContext, in []*common.Payload) ([]*common.Payload, error) { return in, nil },
		}}
		p := &common.Payload{Data: []byte("x")}

		require.NoError(t, visitPayloadInPlace(context.Background(), opts, p))
		require.Equal(t, "x", string(p.GetData()))
	})

	t.Run("wrong payload count is an error", func(t *testing.T) {
		opts := AdminVisitOptions{PayloadOptions: &proxy.VisitPayloadsOptions{
			Visitor: func(*proxy.VisitPayloadsContext, []*common.Payload) ([]*common.Payload, error) { return nil, nil },
		}}

		err := visitPayloadInPlace(context.Background(), opts, &common.Payload{Data: []byte("x")})
		require.ErrorContains(t, err, "returned 0 payloads for a single payload")
	})

	t.Run("nil is a no-op", func(t *testing.T) {
		var calls atomic.Int32
		require.NoError(t, visitPayloadInPlace(context.Background(), sealOpts(&calls), nil))
		require.Zero(t, calls.Load())
	})
}

func TestVisitMessage(t *testing.T) {
	t.Run("delegates to proxy.VisitPayloads", func(t *testing.T) {
		var calls atomic.Int32
		f := &failure.Failure{EncodedAttributes: &common.Payload{Data: []byte("x")}}

		require.NoError(t, visitMessage(context.Background(), sealOpts(&calls), f))
		require.Equal(t, "sealed:x", string(f.GetEncodedAttributes().GetData()))
	})

	t.Run("typed nil is a no-op", func(t *testing.T) {
		var calls atomic.Int32
		var f *failure.Failure

		require.NoError(t, visitMessage(context.Background(), sealOpts(&calls), f))
		require.Zero(t, calls.Load())
	})
}

func startedEvents() []*history.HistoryEvent {
	return []*history.HistoryEvent{{
		EventId:   1,
		EventType: enums.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
		Attributes: &history.HistoryEvent_WorkflowExecutionStartedEventAttributes{
			WorkflowExecutionStartedEventAttributes: &history.WorkflowExecutionStartedEventAttributes{
				Input: &common.Payloads{Payloads: []*common.Payload{{Data: []byte("input")}}},
				SearchAttributes: &common.SearchAttributes{IndexedFields: map[string]*common.Payload{
					"CustomKeyword": {Data: []byte("sa")},
				}},
			},
		},
	}}
}

func TestVisitEventBlob(t *testing.T) {
	t.Run("seals payloads inside the blob and keeps the rest", func(t *testing.T) {
		var calls atomic.Int32
		blob, err := serializer.SerializeEvents(startedEvents())
		require.NoError(t, err)

		require.NoError(t, visitEventBlob(context.Background(), sealOpts(&calls), blob))

		events, err := serializer.DeserializeEvents(blob)
		require.NoError(t, err)
		require.Len(t, events, 1)
		attrs := events[0].GetWorkflowExecutionStartedEventAttributes()
		require.EqualValues(t, 1, events[0].GetEventId())
		require.Equal(t, "sealed:input", string(attrs.GetInput().GetPayloads()[0].GetData()))
		require.Equal(t, "sa", string(attrs.GetSearchAttributes().GetIndexedFields()["CustomKeyword"].GetData()))
		require.EqualValues(t, 1, calls.Load())
	})

	t.Run("empty blob is a no-op", func(t *testing.T) {
		var calls atomic.Int32
		require.NoError(t, visitEventBlob(context.Background(), sealOpts(&calls), &common.DataBlob{}))
		require.NoError(t, visitEventBlob(context.Background(), sealOpts(&calls), nil))
		require.Zero(t, calls.Load())
	})

	t.Run("undecodable blob is an error, never passed through", func(t *testing.T) {
		var calls atomic.Int32
		blob := &common.DataBlob{EncodingType: enums.ENCODING_TYPE_PROTO3, Data: []byte{0xff, 0xff, 0xff}}

		err := visitEventBlob(context.Background(), sealOpts(&calls), blob)
		require.ErrorContains(t, err, "failed to deserialize history events")
	})
}

func TestVisitOpaque(t *testing.T) {
	var got []string
	opts := AdminVisitOptions{Opaque: func(path string, _ []byte) error {
		got = append(got, path)
		return nil
	}}

	require.NoError(t, visitOpaque(opts, "A/Data", nil))
	require.NoError(t, visitOpaque(opts, "B/Data", []byte("x")))
	require.Equal(t, []string{"B/Data"}, got)
}

func TestVisitStateMachineNode(t *testing.T) {
	nested := &persistence.StateMachineNode{
		Children: map[string]*persistence.StateMachineMap{
			"nexus": {MachinesById: map[string]*persistence.StateMachineNode{
				"op": {Children: map[string]*persistence.StateMachineMap{
					"callback": {MachinesById: map[string]*persistence.StateMachineNode{
						"cb": {Data: []byte("deep")},
					}},
				}},
			}},
		},
	}

	t.Run("reaches data in nested children", func(t *testing.T) {
		var got []string
		opts := AdminVisitOptions{Opaque: func(path string, data []byte) error {
			got = append(got, path+"="+string(data))
			return nil
		}}

		require.NoError(t, visitStateMachineNode(context.Background(), opts, "Root", nested))
		require.Equal(t, []string{"Root/Children[nexus]/op/Children[callback]/cb/Data=deep"}, got)
	})

	t.Run("error stops the visit", func(t *testing.T) {
		opts := AdminVisitOptions{Opaque: func(string, []byte) error { return errors.New("refused") }}
		require.ErrorContains(t, visitStateMachineNode(context.Background(), opts, "Root", nested), "refused")
	})

	t.Run("nil node is a no-op", func(t *testing.T) {
		opts := AdminVisitOptions{Opaque: func(string, []byte) error { return errors.New("must not be called") }}
		require.NoError(t, visitStateMachineNode(context.Background(), opts, "Root", nil))
	})
}

func TestVisitAdminPayloadsRequiresOptions(t *testing.T) {
	var calls atomic.Int32
	ok := sealOpts(&calls)

	noVisitor := ok
	noVisitor.PayloadOptions = nil
	require.ErrorContains(t, VisitAdminPayloads(context.Background(), &adminservice.ReapplyEventsRequest{}, noVisitor), "requires a payload visitor")

	noOpaque := ok
	noOpaque.Opaque = nil
	require.ErrorContains(t, VisitAdminPayloads(context.Background(), &adminservice.ReapplyEventsRequest{}, noOpaque), "requires an opaque data handler")
}

// Invalid UTF-8 in a field the 1.22 protos do not know (links) cannot be
// repaired. The blob must be refused, not emptied.
func TestVisitEventBlobUnrepairableUTF8(t *testing.T) {
	var calls atomic.Int32
	events := startedEvents()
	events[0].Links = []*common.Link{{Variant: &common.Link_WorkflowEvent_{
		WorkflowEvent: &common.Link_WorkflowEvent{Namespace: "MARKERNS"},
	}}}
	blob, err := serializer.SerializeEvents(events)
	require.NoError(t, err)
	blob.Data = bytes.Replace(blob.Data, []byte("MARKERNS"), []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, 1)
	original := bytes.Clone(blob.Data)

	err = visitEventBlob(context.Background(), sealOpts(&calls), blob)
	require.ErrorContains(t, err, "history events")
	require.Equal(t, original, blob.Data, "a refused blob is left as it was")
}

func TestVisitAddTasksRequestTask(t *testing.T) {
	chasm := &persistence.ChasmTaskInfo{Data: &common.DataBlob{Data: []byte("component")}}
	cases := map[int32]proto.Message{
		tasks.CategoryIDTransfer:   &persistence.TransferTaskInfo{TaskDetails: &persistence.TransferTaskInfo_ChasmTaskInfo{ChasmTaskInfo: chasm}},
		tasks.CategoryIDTimer:      &persistence.TimerTaskInfo{TaskDetails: &persistence.TimerTaskInfo_ChasmTaskInfo{ChasmTaskInfo: chasm}},
		tasks.CategoryIDVisibility: &persistence.VisibilityTaskInfo{TaskDetails: &persistence.VisibilityTaskInfo_ChasmTaskInfo{ChasmTaskInfo: chasm}},
		tasks.CategoryIDOutbound:   &persistence.OutboundTaskInfo{TaskDetails: &persistence.OutboundTaskInfo_ChasmTaskInfo{ChasmTaskInfo: chasm}},
	}

	for category, info := range cases {
		t.Run(string(info.ProtoReflect().Descriptor().Name()), func(t *testing.T) {
			blob, err := serialization.Encode(info)
			require.NoError(t, err)
			task := &adminservice.AddTasksRequest_Task{CategoryId: category, Blob: blob}

			var got []string
			opts := AdminVisitOptions{Opaque: func(path string, data []byte) error {
				got = append(got, path+"="+string(data))
				return nil
			}}

			require.NoError(t, visitAddTasksRequestTask(context.Background(), opts, "Task", task))
			require.Len(t, got, 1)
			require.Contains(t, got[0], "ChasmTaskInfo/Data=component")

			decoded := info.ProtoReflect().New().Interface()
			require.NoError(t, serialization.Decode(task.GetBlob(), decoded))
			require.True(t, proto.Equal(info, decoded))
		})
	}
}

// A task the proxy cannot decode is opaque, so the caller decides whether it
// may cross unsealed.
func TestVisitAddTasksRequestTaskUndecodable(t *testing.T) {
	cases := map[string]*adminservice.AddTasksRequest_Task{
		"unknown category": {CategoryId: tasks.CategoryIDMemoryTimer, Blob: &common.DataBlob{
			EncodingType: enums.ENCODING_TYPE_PROTO3,
			Data:         []byte{0x08, 0x01},
		}},
		"undecodable blob": {CategoryId: tasks.CategoryIDTransfer, Blob: &common.DataBlob{
			EncodingType: enums.ENCODING_TYPE_PROTO3,
			Data:         []byte{0xff},
		}},
	}

	for name, task := range cases {
		t.Run(name, func(t *testing.T) {
			want := proto.Clone(task)

			var got []string
			opts := AdminVisitOptions{Opaque: func(path string, data []byte) error {
				got = append(got, path+"="+string(data))
				return nil
			}}
			require.NoError(t, visitAddTasksRequestTask(context.Background(), opts, "Task", task))
			require.Equal(t, []string{"Task/Blob=" + string(task.GetBlob().GetData())}, got)
			require.True(t, proto.Equal(want, task), "an opaque blob is left as it is")

			opts.Opaque = func(string, []byte) error { return errors.New("refused") }
			require.ErrorContains(t, visitAddTasksRequestTask(context.Background(), opts, "Task", task), "refused")
		})
	}
}

// One stream message carries tasks from many namespaces, so each payload has to
// be visited with the namespace of the task holding it, including the ones in
// mutable state that sit beside its execution info rather than under it.
func TestVisitAdminPayloadsScopesEachTaskToItsNamespace(t *testing.T) {
	msg := &adminservice.StreamWorkflowReplicationMessagesResponse{
		Attributes: &adminservice.StreamWorkflowReplicationMessagesResponse_Messages{
			Messages: &replication.WorkflowReplicationMessages{
				ReplicationTasks: []*replication.ReplicationTask{
					{Attributes: &replication.ReplicationTask_SyncActivityTaskAttributes{
						SyncActivityTaskAttributes: &replication.SyncActivityTaskAttributes{
							NamespaceId: "ns-a",
							Details:     &common.Payloads{Payloads: []*common.Payload{{Data: []byte("a")}}},
						},
					}},
					{Attributes: &replication.ReplicationTask_SyncWorkflowStateTaskAttributes{
						SyncWorkflowStateTaskAttributes: &replication.SyncWorkflowStateTaskAttributes{
							WorkflowState: &persistence.WorkflowMutableState{
								ExecutionInfo: &persistence.WorkflowExecutionInfo{NamespaceId: "ns-b"},
								ActivityInfos: map[int64]*persistence.ActivityInfo{1: {
									LastHeartbeatDetails: &common.Payloads{Payloads: []*common.Payload{{Data: []byte("b")}}},
								}},
							},
						},
					}},
				},
			},
		},
	}

	seen := map[string]string{}
	opts := AdminVisitOptions{
		PayloadOptions: &proxy.VisitPayloadsOptions{
			Visitor: func(vctx *proxy.VisitPayloadsContext, in []*common.Payload) ([]*common.Payload, error) {
				for _, p := range in {
					id, ok := namespaceIDFrom(vctx)
					require.True(t, ok, "payload %q visited without a namespace ID", p.GetData())
					seen[string(p.GetData())] = id
				}
				return in, nil
			},
		},
		Opaque: func(string, []byte) error { return nil },
	}

	require.NoError(t, VisitAdminPayloads(context.Background(), msg, opts))
	require.Equal(t, map[string]string{"a": "ns-a", "b": "ns-b"}, seen)
}

// A mutation lays out its activities beside its execution info just as full
// mutable state does, and a unary SyncWorkflowStateResponse has no task around
// it to supply the ID instead.
func TestVisitAdminPayloadsScopesMutationsToTheirNamespace(t *testing.T) {
	msg := &adminservice.SyncWorkflowStateResponse{
		VersionedTransitionArtifact: &replication.VersionedTransitionArtifact{
			StateAttributes: &replication.VersionedTransitionArtifact_SyncWorkflowStateMutationAttributes{
				SyncWorkflowStateMutationAttributes: &replication.SyncWorkflowStateMutationAttributes{
					StateMutation: &persistence.WorkflowMutableStateMutation{
						ExecutionInfo: &persistence.WorkflowExecutionInfo{NamespaceId: "ns-a"},
						UpdatedActivityInfos: map[int64]*persistence.ActivityInfo{1: {
							LastHeartbeatDetails: &common.Payloads{Payloads: []*common.Payload{{Data: []byte("a")}}},
						}},
					},
				},
			},
		},
	}

	seen := map[string]string{}
	opts := AdminVisitOptions{
		PayloadOptions: &proxy.VisitPayloadsOptions{
			Visitor: func(vctx *proxy.VisitPayloadsContext, in []*common.Payload) ([]*common.Payload, error) {
				for _, p := range in {
					id, ok := namespaceIDFrom(vctx)
					require.True(t, ok, "payload %q visited without a namespace ID", p.GetData())
					seen[string(p.GetData())] = id
				}
				return in, nil
			},
		},
		Opaque: func(string, []byte) error { return nil },
	}

	require.NoError(t, VisitAdminPayloads(context.Background(), msg, opts))
	require.Equal(t, map[string]string{"a": "ns-a"}, seen)
}

// One stream message carries tasks from many runs, so each payload has to be
// visited with the run of the task holding it. A continue-as-new run's events
// ride along in its parent's task and are visited under the parent's run.
func TestVisitAdminPayloadsCarriesRun(t *testing.T) {
	blob := func(data string) *common.DataBlob {
		b, err := serializer.SerializeEvents([]*history.HistoryEvent{{
			EventId:   1,
			EventType: enums.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
			Attributes: &history.HistoryEvent_WorkflowExecutionStartedEventAttributes{
				WorkflowExecutionStartedEventAttributes: &history.WorkflowExecutionStartedEventAttributes{
					Input: &common.Payloads{Payloads: []*common.Payload{{Data: []byte(data)}}},
				},
			},
		}})
		require.NoError(t, err)
		return b
	}
	task := func(ns, wf, run, prefix string) *replication.ReplicationTask {
		return &replication.ReplicationTask{Attributes: &replication.ReplicationTask_HistoryTaskAttributes{
			HistoryTaskAttributes: &replication.HistoryTaskAttributes{
				NamespaceId:  ns,
				WorkflowId:   wf,
				RunId:        run,
				Events:       blob(prefix),
				NewRunEvents: blob(prefix + "-new"),
			},
		}}
	}
	msg := &adminservice.StreamWorkflowReplicationMessagesResponse{
		Attributes: &adminservice.StreamWorkflowReplicationMessagesResponse_Messages{
			Messages: &replication.WorkflowReplicationMessages{
				ReplicationTasks: []*replication.ReplicationTask{
					task("ns-a", "wf-a", "run-a", "a"),
					task("ns-b", "wf-b", "run-b", "b"),
				},
			},
		},
	}

	seen := map[string]RunRef{}
	opts := AdminVisitOptions{
		PayloadOptions: &proxy.VisitPayloadsOptions{
			Visitor: func(vctx *proxy.VisitPayloadsContext, in []*common.Payload) ([]*common.Payload, error) {
				for _, p := range in {
					r, ok := runFrom(vctx)
					require.True(t, ok, "payload %q visited without a run", p.GetData())
					seen[string(p.GetData())] = r
				}
				return in, nil
			},
		},
		Opaque: func(string, []byte) error { return nil },
	}

	require.NoError(t, VisitAdminPayloads(context.Background(), msg, opts))
	runA := RunRef{NamespaceID: "ns-a", WorkflowID: "wf-a", RunID: "run-a"}
	runB := RunRef{NamespaceID: "ns-b", WorkflowID: "wf-b", RunID: "run-b"}
	require.Equal(t, map[string]RunRef{"a": runA, "a-new": runA, "b": runB, "b-new": runB}, seen)
}

// A mutation nested in a task names its run through execution_info and
// execution_state, which a partial mutation can leave empty. Empty inner IDs
// must not erase the task's run.
func TestVisitAdminPayloadsInnerRunInheritsEmptyFields(t *testing.T) {
	msg := &adminservice.StreamWorkflowReplicationMessagesResponse{
		Attributes: &adminservice.StreamWorkflowReplicationMessagesResponse_Messages{
			Messages: &replication.WorkflowReplicationMessages{
				ReplicationTasks: []*replication.ReplicationTask{
					{Attributes: &replication.ReplicationTask_SyncVersionedTransitionTaskAttributes{
						SyncVersionedTransitionTaskAttributes: &replication.SyncVersionedTransitionTaskAttributes{
							NamespaceId: "ns-a",
							WorkflowId:  "wf-a",
							RunId:       "run-a",
							VersionedTransitionArtifact: &replication.VersionedTransitionArtifact{
								StateAttributes: &replication.VersionedTransitionArtifact_SyncWorkflowStateMutationAttributes{
									SyncWorkflowStateMutationAttributes: &replication.SyncWorkflowStateMutationAttributes{
										StateMutation: &persistence.WorkflowMutableStateMutation{
											ExecutionInfo: &persistence.WorkflowExecutionInfo{},
											UpdatedActivityInfos: map[int64]*persistence.ActivityInfo{1: {
												LastHeartbeatDetails: &common.Payloads{Payloads: []*common.Payload{{Data: []byte("a")}}},
											}},
										},
									},
								},
							},
						},
					}},
				},
			},
		},
	}

	seen := map[string]RunRef{}
	opts := AdminVisitOptions{
		PayloadOptions: &proxy.VisitPayloadsOptions{
			Visitor: func(vctx *proxy.VisitPayloadsContext, in []*common.Payload) ([]*common.Payload, error) {
				for _, p := range in {
					r, ok := runFrom(vctx)
					require.True(t, ok, "payload %q visited without a run", p.GetData())
					seen[string(p.GetData())] = r
				}
				return in, nil
			},
		},
		Opaque: func(string, []byte) error { return nil },
	}

	require.NoError(t, VisitAdminPayloads(context.Background(), msg, opts))
	require.Equal(t, map[string]RunRef{"a": {NamespaceID: "ns-a", WorkflowID: "wf-a", RunID: "run-a"}}, seen)
}

// A workflow's mutable state names its task queue in execution_info, and the
// payloads under it see that queue along with the run.
func TestVisitAdminPayloadsScopesTaskQueue(t *testing.T) {
	msg := &adminservice.StreamWorkflowReplicationMessagesResponse{
		Attributes: &adminservice.StreamWorkflowReplicationMessagesResponse_Messages{
			Messages: &replication.WorkflowReplicationMessages{
				ReplicationTasks: []*replication.ReplicationTask{
					{Attributes: &replication.ReplicationTask_SyncWorkflowStateTaskAttributes{
						SyncWorkflowStateTaskAttributes: &replication.SyncWorkflowStateTaskAttributes{
							WorkflowState: &persistence.WorkflowMutableState{
								ExecutionInfo:  &persistence.WorkflowExecutionInfo{NamespaceId: "ns-a", WorkflowId: "wf-a", TaskQueue: "tq-a"},
								ExecutionState: &persistence.WorkflowExecutionState{RunId: "run-a"},
								ActivityInfos: map[int64]*persistence.ActivityInfo{1: {
									LastHeartbeatDetails: &common.Payloads{Payloads: []*common.Payload{{Data: []byte("a")}}},
								}},
							},
						},
					}},
				},
			},
		},
	}

	seen := map[string]RunRef{}
	opts := AdminVisitOptions{
		PayloadOptions: &proxy.VisitPayloadsOptions{
			Visitor: func(vctx *proxy.VisitPayloadsContext, in []*common.Payload) ([]*common.Payload, error) {
				for _, p := range in {
					r, ok := runFrom(vctx)
					require.True(t, ok, "payload %q visited without a run", p.GetData())
					seen[string(p.GetData())] = r
				}
				return in, nil
			},
		},
		Opaque: func(string, []byte) error { return nil },
	}

	require.NoError(t, VisitAdminPayloads(context.Background(), msg, opts))
	require.Equal(t, map[string]RunRef{"a": {NamespaceID: "ns-a", WorkflowID: "wf-a", RunID: "run-a", TaskQueue: "tq-a"}}, seen)
}

// eventsOn serializes a batch whose first event is the start of a run on task
// queue tq, holding payload data, or a workflow task scheduled event when tq
// is empty.
func eventsOn(t *testing.T, tq, data string) *common.DataBlob {
	t.Helper()
	input := &common.Payloads{Payloads: []*common.Payload{{Data: []byte(data)}}}
	event := &history.HistoryEvent{
		EventId:   1,
		EventType: enums.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
		Attributes: &history.HistoryEvent_WorkflowExecutionStartedEventAttributes{
			WorkflowExecutionStartedEventAttributes: &history.WorkflowExecutionStartedEventAttributes{
				TaskQueue: &taskqueue.TaskQueue{Name: tq},
				Input:     input,
			},
		},
	}
	if tq == "" {
		event = &history.HistoryEvent{
			EventId:   5,
			EventType: enums.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED,
			Attributes: &history.HistoryEvent_WorkflowExecutionSignaledEventAttributes{
				WorkflowExecutionSignaledEventAttributes: &history.WorkflowExecutionSignaledEventAttributes{Input: input},
			},
		}
	}
	b, err := serializer.SerializeEvents([]*history.HistoryEvent{event})
	require.NoError(t, err)
	return b
}

// A blob of a run's own history that starts with its started event names the
// run's task queue, so the payloads in it see the queue and classifying the
// run needs no lookup. A new run's events from continue-as-new belong to the
// parent's scope and must not lend the parent their queue, and later batches
// carry none.
func TestVisitAdminPayloadsTakesTaskQueueFromStartedEvent(t *testing.T) {
	msg := &adminservice.StreamWorkflowReplicationMessagesResponse{
		Attributes: &adminservice.StreamWorkflowReplicationMessagesResponse_Messages{
			Messages: &replication.WorkflowReplicationMessages{
				ReplicationTasks: []*replication.ReplicationTask{
					{Attributes: &replication.ReplicationTask_HistoryTaskAttributes{
						HistoryTaskAttributes: &replication.HistoryTaskAttributes{
							NamespaceId:   "ns-a",
							WorkflowId:    "wf-a",
							RunId:         "run-a",
							Events:        eventsOn(t, "tq-a", "start"),
							EventsBatches: []*common.DataBlob{eventsOn(t, "", "later")},
							NewRunEvents:  eventsOn(t, "tq-new", "new"),
						},
					}},
				},
			},
		},
	}

	seen := map[string]RunRef{}
	opts := AdminVisitOptions{
		PayloadOptions: &proxy.VisitPayloadsOptions{
			Visitor: func(vctx *proxy.VisitPayloadsContext, in []*common.Payload) ([]*common.Payload, error) {
				for _, p := range in {
					r, ok := runFrom(vctx)
					require.True(t, ok, "payload %q visited without a run", p.GetData())
					seen[string(p.GetData())] = r
				}
				return in, nil
			},
		},
		Opaque: func(string, []byte) error { return nil },
	}

	require.NoError(t, VisitAdminPayloads(context.Background(), msg, opts))
	run := RunRef{NamespaceID: "ns-a", WorkflowID: "wf-a", RunID: "run-a"}
	started := run
	started.TaskQueue = "tq-a"
	require.Equal(t, map[string]RunRef{"start": started, "later": run, "new": run}, seen)
}

// Without a run to attach it to, a started event's task queue is not put on
// the context: a queue alone names no run.
func TestVisitRunHistoryBlobWithoutRun(t *testing.T) {
	var ref *RunRef
	opts := AdminVisitOptions{
		PayloadOptions: &proxy.VisitPayloadsOptions{
			Visitor: func(vctx *proxy.VisitPayloadsContext, in []*common.Payload) ([]*common.Payload, error) {
				if r, ok := runFrom(vctx); ok {
					ref = &r
				}
				return in, nil
			},
		},
		Opaque: func(string, []byte) error { return nil },
	}

	require.NoError(t, visitRunHistoryBlob(context.Background(), opts, eventsOn(t, "temporal-sys-per-ns-tq", "start")))
	require.Nil(t, ref)
}

func TestVisitAdminPayloadsTagsHeartbeatDetails(t *testing.T) {
	msg := &adminservice.StreamWorkflowReplicationMessagesResponse{
		Attributes: &adminservice.StreamWorkflowReplicationMessagesResponse_Messages{
			Messages: &replication.WorkflowReplicationMessages{
				ReplicationTasks: []*replication.ReplicationTask{
					{Attributes: &replication.ReplicationTask_SyncActivityTaskAttributes{
						SyncActivityTaskAttributes: &replication.SyncActivityTaskAttributes{
							NamespaceId: "ns-a",
							Details:     &common.Payloads{Payloads: []*common.Payload{{Data: []byte("details")}}},
							LastFailure: &failure.Failure{
								EncodedAttributes: &common.Payload{Data: []byte("failure")},
							},
						},
					}},
				},
			},
		},
	}

	seen := map[string]bool{}
	opts := AdminVisitOptions{
		PayloadOptions: &proxy.VisitPayloadsOptions{
			Visitor: func(vctx *proxy.VisitPayloadsContext, in []*common.Payload) ([]*common.Payload, error) {
				for _, p := range in {
					seen[string(p.GetData())] = inHeartbeatDetails(vctx)
				}
				return in, nil
			},
		},
		Opaque: func(string, []byte) error { return nil },
	}

	require.NoError(t, VisitAdminPayloads(context.Background(), msg, opts))
	require.Equal(t, map[string]bool{"details": true, "failure": false}, seen)
}
