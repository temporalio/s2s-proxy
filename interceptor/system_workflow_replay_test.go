package interceptor

import (
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/proxy"
	sdkpb "go.temporal.io/api/sdk/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	adminservice "go.temporal.io/server/api/adminservice/v1"
	deploymentspb "go.temporal.io/server/api/deployment/v1"
	replication "go.temporal.io/server/api/replication/v1"
	schedspb "go.temporal.io/server/api/schedule/v1"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/payload"
	"go.temporal.io/server/service/worker/scheduler"
	"go.temporal.io/server/service/worker/workerdeployment"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// The system worker has no codec, so a history it replays has to come through the proxy with everything it
// decodes still readable. These tests take the histories the server keeps to test its own workflows, put them
// through the encryptor as a system workflow's, and replay what comes out with the server's own workflow code
// and no codec. A payload the worker needs that was sealed, or one that was not sealed when it should have been,
// fails here, at build time, and not on a Cloud cluster after a failover.

func serverModuleDir(t *testing.T) string {
	t.Helper()

	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "go.temporal.io/server").Output()
	require.NoError(t, err)

	return strings.TrimSpace(string(out))
}

func loadHistory(t *testing.T, filename string) *historypb.History {
	t.Helper()

	f, err := os.Open(filename)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	r, err := gzip.NewReader(f)
	require.NoError(t, err)
	defer func() { _ = r.Close() }()

	history, err := client.HistoryFromJSON(r, client.HistoryJSONOptions{})
	require.NoError(t, err)

	return history
}

// path is a way the admin service carries a history to the peer, and so a way a policy has to find the workflow ID
// of the events it seals.
type path struct {
	name string
	// seal puts events through the encryptor as the history of the workflow workflowID, and returns what the peer
	// would store.
	seal func(t *testing.T, e *AdminEncryptor, workflowID string, events []*historypb.HistoryEvent) []*historypb.HistoryEvent
}

var paths = []path{
	{"raw history", sealedAsRawHistory},
	{"replication task", sealedAsReplicationTask},
}

func sealingEncryptor(t *testing.T) *AdminEncryptor {
	t.Helper()

	// Failures are sealed too, as they are wherever the customer turns that on.
	cfg := reverseConfig(&fakeVault{})
	cfg.EncodeFailures = true

	return requireAdminEncryptor(t, cfg)
}

// sealedAsRawHistory is how a reply to a request for a workflow's history carries it. The reply names no
// execution, so the policy takes the workflow ID from the request.
func sealedAsRawHistory(t *testing.T, e *AdminEncryptor, workflowID string, events []*historypb.HistoryEvent) []*historypb.HistoryEvent {
	t.Helper()

	blob, err := serializer.SerializeEvents(events)
	require.NoError(t, err)

	reply := &adminservice.GetWorkflowExecutionRawHistoryV2Response{HistoryBatches: []*commonpb.DataBlob{blob}}
	request := &adminservice.GetWorkflowExecutionRawHistoryV2Request{
		NamespaceId: "ns-id",
		Execution:   &commonpb.WorkflowExecution{WorkflowId: workflowID},
	}
	require.NoError(t, adminCall(t, e.Unary, request, reply, func() error { return nil }))

	out, err := serializer.DeserializeEvents(reply.GetHistoryBatches()[0])
	require.NoError(t, err)

	return out
}

// sealedAsReplicationTask is how replication carries it: a task that names the workflow itself.
func sealedAsReplicationTask(t *testing.T, e *AdminEncryptor, workflowID string, events []*historypb.HistoryEvent) []*historypb.HistoryEvent {
	t.Helper()

	blob, err := serializer.SerializeEvents(events)
	require.NoError(t, err)

	reply := dlqReply(&replication.ReplicationTask{Attributes: &replication.ReplicationTask_HistoryTaskAttributes{
		HistoryTaskAttributes: &replication.HistoryTaskAttributes{NamespaceId: "ns-id", WorkflowId: workflowID, RunId: "run", Events: blob},
	}})
	require.NoError(t, adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error { return nil }))

	out, err := serializer.DeserializeEvents(reply.GetReplicationTasks()[0].GetHistoryTaskAttributes().GetEvents())
	require.NoError(t, err)

	return out
}

// normalised returns history with every payload that holds a proto message written the one way. Serializing a
// message does not keep the order of its maps, so two payloads of the same message can differ in their bytes.
func normalised(t *testing.T, history *historypb.History) *historypb.History {
	t.Helper()

	out := proto.Clone(history).(*historypb.History)
	for _, e := range out.GetEvents() {
		require.NoError(t, proxy.VisitPayloads(context.Background(), e, proxy.VisitPayloadsOptions{
			Visitor: func(_ *proxy.VisitPayloadsContext, ps []*commonpb.Payload) ([]*commonpb.Payload, error) {
				for _, p := range ps {
					name := string(p.GetMetadata()["messageType"])
					if string(p.GetMetadata()["encoding"]) != "binary/protobuf" || name == "" {
						continue
					}
					mt, err := protoregistry.GlobalTypes.FindMessageByName(protoreflect.FullName(name))
					if err != nil {
						continue
					}
					m := mt.New().Interface()
					if err := proto.Unmarshal(p.GetData(), m); err != nil {
						continue
					}
					p.Data, _ = proto.MarshalOptions{Deterministic: true}.Marshal(m)
				}
				return ps, nil
			},
		}))
	}

	return out
}

// sealedAs puts history through the encryptor by the given path.
func sealedAs(t *testing.T, via path, workflowID string, history *historypb.History) *historypb.History {
	t.Helper()

	return &historypb.History{Events: via.seal(t, sealingEncryptor(t), workflowID, history.GetEvents())}
}

// openedAs puts history through the encryptor that opens what the peer sent, by the same path.
func openedAs(t *testing.T, via path, workflowID string, history *historypb.History) *historypb.History {
	t.Helper()

	return &historypb.History{Events: via.seal(t, requireAdminEncryptor(t, adminConfig(&fakeVault{})), workflowID, history.GetEvents())}
}

// requireSameHistory requires that opening what was sealed gives back the history that was sealed. It is
// what a cluster on the other side stores when the proxy there opens a system workflow's history, and if it
// differs the workflow cannot be replayed there.
func requireSameHistory(t *testing.T, want, got *historypb.History) {
	t.Helper()

	want, got = normalised(t, want), normalised(t, got)

	require.Len(t, got.GetEvents(), len(want.GetEvents()))
	for i := range want.GetEvents() {
		require.True(t, proto.Equal(want.GetEvents()[i], got.GetEvents()[i]),
			"event %d %s is not what was sealed:\nwant %v\ngot  %v", want.GetEvents()[i].GetEventId(), want.GetEvents()[i].GetEventType(), want.GetEvents()[i], got.GetEvents()[i])
	}
}

func schedulerReplayer() worker.WorkflowReplayer {
	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflowWithOptions(scheduler.SchedulerWorkflow, workflow.RegisterOptions{Name: scheduler.WorkflowType})

	return replayer
}

// withCustomerData plants canaries where a schedule holds the customer's data: the input, memo, header and user
// metadata of the workflow it starts, and a last completion result. The worker copies them and decodes none, so
// the history still replays, and a canary left readable after sealing is a leak.
func withCustomerData(t *testing.T, history *historypb.History) *historypb.History {
	t.Helper()

	out := proto.Clone(history).(*historypb.History)
	started := out.GetEvents()[0].GetWorkflowExecutionStartedEventAttributes()
	input := started.GetInput().GetPayloads()[0]

	// The server wrote the message as proto JSON or as binary proto, depending on its version.
	isJSON := string(input.GetMetadata()["encoding"]) == "json/protobuf"
	args := &schedspb.StartScheduleArgs{}
	if isJSON {
		require.NoError(t, protojson.Unmarshal(input.GetData(), args))
	} else {
		require.NoError(t, proto.Unmarshal(input.GetData(), args))
	}

	canary := func(name string) *commonpb.Payload { return payload.EncodeString("CANARY-" + name) }
	start := args.GetSchedule().GetAction().GetStartWorkflow()
	require.NotNil(t, start, "the fixture's schedule starts a workflow")

	start.Input = &commonpb.Payloads{Payloads: []*commonpb.Payload{canary("input")}}
	start.Memo = &commonpb.Memo{Fields: map[string]*commonpb.Payload{"m": canary("memo")}}
	start.Header = &commonpb.Header{Fields: map[string]*commonpb.Payload{"h": canary("header")}}
	start.UserMetadata = &sdkpb.UserMetadata{Summary: canary("summary")}
	if args.State == nil {
		args.State = &schedspb.InternalState{}
	}
	args.State.LastCompletionResult = &commonpb.Payloads{Payloads: []*commonpb.Payload{canary("result")}}
	args.State.ContinuedFailure = &failurepb.Failure{Message: "CANARY-failure"}

	var data []byte
	var err error
	if isJSON {
		data, err = protojson.Marshal(args)
	} else {
		data, err = proto.Marshal(args)
	}
	require.NoError(t, err)
	input.Data = data

	return out
}

func schedulerFixtures(t *testing.T) []string {
	t.Helper()

	files, err := filepath.Glob(filepath.Join(serverModuleDir(t), "service/worker/scheduler/testdata/replay_*.json.gz"))
	require.NoError(t, err)
	require.NotEmpty(t, files, "the server's scheduler histories are the fixtures, and none was found")

	return files
}

// A schedule's history replays, with no codec, after the proxy has sealed it, and the customer's data in it
// is gone. The same history sealed as an ordinary workflow's cannot replay, or this would prove nothing.
func TestSchedulerHistoriesReplayWhenSealed(t *testing.T) {
	logger := log.NewSdkLogger(log.NewTestLogger())

	for _, file := range schedulerFixtures(t) {
		for _, via := range paths {
			t.Run(filepath.Base(file)+" by "+via.name, func(t *testing.T) {
				history := withCustomerData(t, loadHistory(t, file))

				// The replayer changes the history it is given, so every replay gets its own copy.
				clone := func(h *historypb.History) *historypb.History { return proto.Clone(h).(*historypb.History) }

				require.NoError(t, schedulerReplayer().ReplayWorkflowHistory(logger, clone(history)), "the history replays as it is")

				sealed := sealedAs(t, via, "temporal-sys-scheduler:replay", history)
				require.NoError(t, schedulerReplayer().ReplayWorkflowHistory(logger, clone(sealed)),
					"the history replays after the proxy has sealed it as a schedule's")

				wire, err := proto.Marshal(sealed)
				require.NoError(t, err)
				require.NotContains(t, string(wire), "CANARY", "customer data is readable after the proxy sealed the history")

				requireSameHistory(t, history, openedAs(t, via, "temporal-sys-scheduler:replay", sealed))

				ordinary := sealedAs(t, via, "wf", history)
				require.Error(t, schedulerReplayer().ReplayWorkflowHistory(logger, clone(ordinary)),
					"a history sealed whole cannot replay, or this test would not notice a payload left sealed")
			})
		}
	}
}

func deploymentReplayer(version workerdeployment.DeploymentWorkflowVersion) worker.WorkflowReplayer {
	replayer := worker.NewWorkflowReplayer()

	versionWorkflow := func(ctx workflow.Context, args *deploymentspb.WorkerDeploymentVersionWorkflowArgs) error {
		return workerdeployment.VersionWorkflow(ctx, nil,
			func() time.Duration { return 5 * time.Minute },
			func() time.Duration { return 3 * time.Minute },
			args)
	}
	deploymentWorkflow := func(ctx workflow.Context, args *deploymentspb.WorkerDeploymentWorkflowArgs) error {
		return workerdeployment.Workflow(ctx,
			func() workerdeployment.DeploymentWorkflowVersion { return version },
			func() int { return 100 },
			func() bool { return true },
			args)
	}

	replayer.RegisterWorkflowWithOptions(versionWorkflow, workflow.RegisterOptions{Name: workerdeployment.WorkerDeploymentVersionWorkflowType})
	replayer.RegisterWorkflowWithOptions(deploymentWorkflow, workflow.RegisterOptions{Name: workerdeployment.WorkerDeploymentWorkflowType})

	return replayer
}

func TestWorkerDeploymentHistoriesReplayWhenSealed(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(serverModuleDir(t),
		fmt.Sprintf("service/worker/workerdeployment/replaytester/testdata/v[0-%d]/run_*/replay_*.json.gz", workerdeployment.VersionDataRevisionNumber)))
	require.NoError(t, err)
	require.NotEmpty(t, files, "the server's deployment histories are the fixtures, and none was found")

	logger := log.NewSdkLogger(log.NewTestLogger())
	replayer := deploymentReplayer(workerdeployment.VersionDataRevisionNumber)

	for _, file := range files {
		rel, _ := filepath.Rel(serverModuleDir(t), file)
		t.Run(rel, func(t *testing.T) {
			history := loadHistory(t, file)
			clone := func(h *historypb.History) *historypb.History { return proto.Clone(h).(*historypb.History) }
			if err := replayer.ReplayWorkflowHistory(logger, clone(history)); err != nil {
				t.Skipf("the server's own replay does not accept this history under this configuration: %v", err)
			}

			id := "temporal-sys-worker-deployment:replay"
			if strings.Contains(file, "version") {
				id = "temporal-sys-worker-deployment-version:replay"
			}

			sealed := sealedAs(t, paths[0], id, history)
			require.NoError(t, replayer.ReplayWorkflowHistory(logger, clone(sealed)),
				"the history replays after the proxy has sealed it as a deployment's")

			requireSameHistory(t, history, openedAs(t, paths[0], id, sealed))
		})
	}
}
