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
	"go.temporal.io/proxy/pkg/crypto"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	adminservice "go.temporal.io/server/api/adminservice/v1"
	deploymentspb "go.temporal.io/server/api/deployment/v1"
	replication "go.temporal.io/server/api/replication/v1"
	schedspb "go.temporal.io/server/api/schedule/v1"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/payload"
	"go.temporal.io/server/common/worker_versioning"
	"go.temporal.io/server/service/worker/scheduler"
	"go.temporal.io/server/service/worker/workerdeployment"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// The system worker has no codec, so a history it replays has to come through
// the proxy with everything it decodes still readable. These tests take the
// histories the server keeps to test its own workflows, seal them through the
// encryptor as a system run's, and replay what comes out with the server's own
// workflow code and no codec. A payload the worker needs that was sealed, or
// customer data left readable, fails here and not on a cluster after a
// failover.

// replayRun is the run every replayed history is sealed as. Whether it is a
// system run is up to the classifier the encryptor is given.
const replayRun = "run-a"

// scheduleReplayID is the workflow ID a replayed schedule's history is sealed
// under, with the server's reserved scheduler prefix.
const scheduleReplayID = "temporal-sys-scheduler:replay"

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

// carrier is a way the admin service carries a history to the peer, and so a
// way the encryptor has to find the run of the events it seals.
type carrier struct {
	name string
	// pass puts events through e as the history of replayRun of workflow wf
	// and returns what comes out the other side.
	pass func(t *testing.T, e *AdminEncryptor, wf string, events []*historypb.HistoryEvent) []*historypb.HistoryEvent
}

var carriers = []carrier{
	{"raw history", passAsRawHistory},
	{"replication task", passAsReplicationTask},
}

// passAsRawHistory is how a reply to a request for a run's history carries it.
// The reply names no execution, so the run comes from the request.
func passAsRawHistory(t *testing.T, e *AdminEncryptor, wf string, events []*historypb.HistoryEvent) []*historypb.HistoryEvent {
	t.Helper()

	blob, err := serializer.SerializeEvents(events)
	require.NoError(t, err)

	reply := &adminservice.GetWorkflowExecutionRawHistoryV2Response{HistoryBatches: []*commonpb.DataBlob{blob}}
	request := &adminservice.GetWorkflowExecutionRawHistoryV2Request{
		NamespaceId: "ns-id",
		Execution:   &commonpb.WorkflowExecution{WorkflowId: wf, RunId: replayRun},
	}
	require.NoError(t, adminCall(t, e.Unary, request, reply, func() error { return nil }))

	out, err := serializer.DeserializeEvents(reply.GetHistoryBatches()[0])
	require.NoError(t, err)

	return out
}

// passAsReplicationTask is how replication carries it: a task that names the
// run itself.
func passAsReplicationTask(t *testing.T, e *AdminEncryptor, wf string, events []*historypb.HistoryEvent) []*historypb.HistoryEvent {
	t.Helper()

	blob, err := serializer.SerializeEvents(events)
	require.NoError(t, err)

	reply := dlqReply(&replication.ReplicationTask{Attributes: &replication.ReplicationTask_HistoryTaskAttributes{
		HistoryTaskAttributes: &replication.HistoryTaskAttributes{
			NamespaceId: "ns-id", WorkflowId: wf, RunId: replayRun, Events: blob,
		},
	}})
	require.NoError(t, adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error { return nil }))

	out, err := serializer.DeserializeEvents(reply.GetReplicationTasks()[0].GetHistoryTaskAttributes().GetEvents())
	require.NoError(t, err)

	return out
}

// replayVault is the vault a test seals and opens with.
func replayVault(t *testing.T) Vault {
	t.Helper()

	return realVault(t, crypto.BindingPermissive)
}

// sealedAs seals history by via as replayRun's of workflow wf, a system run
// when system is set and a customer run otherwise. The workflow ID matters
// even though the classifier decides what is a system run: the memo keys the
// server owns are scoped by it. Failures are sealed too, as they are
// wherever the customer turns that on.
func sealedAs(t *testing.T, v Vault, via carrier, wf string, system bool, history *historypb.History) *historypb.History {
	t.Helper()

	cfg := reverseConfig(v)
	cfg.EncodeFailures = true
	cfg.Runs = &fakeRuns{system: map[string]bool{replayRun: system}}

	return &historypb.History{Events: via.pass(t, requireAdminEncryptor(t, cfg), wf, history.GetEvents())}
}

// openedAs opens what the peer sent as a system run's, by the same carrier.
func openedAs(t *testing.T, v Vault, via carrier, wf string, history *historypb.History) *historypb.History {
	t.Helper()

	cfg := adminConfig(v)
	cfg.EncodeFailures = true
	cfg.Runs = &fakeRuns{system: map[string]bool{replayRun: true}}

	return &historypb.History{Events: via.pass(t, requireAdminEncryptor(t, cfg), wf, history.GetEvents())}
}

// normalised returns history with every payload that holds a proto message
// written the one way. Serializing a message does not keep the order of its
// maps, so two payloads of the same message can differ in their bytes.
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

// requireSameHistory requires that opening what was sealed gives back the
// history that was sealed. It is what the peer stores when its proxy opens a
// system run's history, and if it differs the run cannot be replayed there.
func requireSameHistory(t *testing.T, want, got *historypb.History) {
	t.Helper()

	want, got = normalised(t, want), normalised(t, got)

	require.Len(t, got.GetEvents(), len(want.GetEvents()))
	for i := range want.GetEvents() {
		require.True(t, proto.Equal(want.GetEvents()[i], got.GetEvents()[i]),
			"event %d %s is not what was sealed:\nwant %v\ngot  %v",
			want.GetEvents()[i].GetEventId(), want.GetEvents()[i].GetEventType(), want.GetEvents()[i], got.GetEvents()[i])
	}
}

// cloneHistory copies h. The replayer changes the history it is given, so
// every replay gets its own copy.
func cloneHistory(h *historypb.History) *historypb.History {
	return proto.Clone(h).(*historypb.History)
}

func schedulerReplayer() worker.WorkflowReplayer {
	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflowWithOptions(scheduler.SchedulerWorkflow, workflow.RegisterOptions{Name: scheduler.WorkflowType})

	return replayer
}

// withCustomerData plants canaries where a schedule holds the customer's data:
// the input, memo, header and user metadata of the workflow it starts, a last
// completion result and a continued failure. The worker copies them and
// decodes none, so the history still replays, and a canary left readable after
// sealing is a leak.
func withCustomerData(t *testing.T, history *historypb.History) *historypb.History {
	t.Helper()

	out := proto.Clone(history).(*historypb.History)
	started := out.GetEvents()[0].GetWorkflowExecutionStartedEventAttributes()
	input := started.GetInput().GetPayloads()[0]

	// The server wrote the message as proto JSON or as binary proto, depending
	// on its version.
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

// A schedule's history replays, with no codec, after the proxy has sealed it
// as a system run's, and the customer's data in it is gone. The same history
// sealed as a customer run's cannot replay, or this would prove nothing.
func TestSchedulerHistoriesReplayWhenSealed(t *testing.T) {
	logger := log.NewSdkLogger(log.NewTestLogger())

	for _, file := range schedulerFixtures(t) {
		for _, via := range carriers {
			t.Run(filepath.Base(file)+" by "+via.name, func(t *testing.T) {
				v := replayVault(t)
				history := withCustomerData(t, loadHistory(t, file))

				require.NoError(t, schedulerReplayer().ReplayWorkflowHistory(logger, cloneHistory(history)),
					"the history replays as it is")

				sealed := sealedAs(t, v, via, scheduleReplayID, true, history)
				require.NoError(t, schedulerReplayer().ReplayWorkflowHistory(logger, cloneHistory(sealed)),
					"the history replays after the proxy has sealed it as a system run's")

				wire, err := proto.Marshal(sealed)
				require.NoError(t, err)
				require.NotContains(t, string(wire), "CANARY", "customer data is readable after the proxy sealed the history")

				requireSameHistory(t, history, openedAs(t, v, via, scheduleReplayID, sealed))

				ordinary := sealedAs(t, v, via, scheduleReplayID, false, history)
				require.Error(t, schedulerReplayer().ReplayWorkflowHistory(logger, cloneHistory(ordinary)),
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

	replayer.RegisterWorkflowWithOptions(versionWorkflow,
		workflow.RegisterOptions{Name: workerdeployment.WorkerDeploymentVersionWorkflowType})
	replayer.RegisterWorkflowWithOptions(deploymentWorkflow,
		workflow.RegisterOptions{Name: workerdeployment.WorkerDeploymentWorkflowType})

	return replayer
}

// A worker deployment's or deployment version's history replays, with no
// codec, after the proxy has sealed it as a system run's, and opening it gives
// back what was sealed.
func TestWorkerDeploymentHistoriesReplayWhenSealed(t *testing.T) {
	dir := serverModuleDir(t)
	files, err := filepath.Glob(filepath.Join(dir, fmt.Sprintf(
		"service/worker/workerdeployment/replaytester/testdata/v[0-%d]/run_*/replay_*.json.gz",
		workerdeployment.VersionDataRevisionNumber)))
	require.NoError(t, err)
	require.NotEmpty(t, files, "the server's deployment histories are the fixtures, and none was found")

	logger := log.NewSdkLogger(log.NewTestLogger())
	replayer := deploymentReplayer(workerdeployment.VersionDataRevisionNumber)
	via := carriers[0]

	for _, file := range files {
		rel, err := filepath.Rel(dir, file)
		require.NoError(t, err)

		t.Run(rel, func(t *testing.T) {
			v := replayVault(t)
			history := loadHistory(t, file)
			if err := replayer.ReplayWorkflowHistory(logger, cloneHistory(history)); err != nil {
				t.Skipf("the server's own replay does not accept this history under this configuration: %v", err)
			}

			id := worker_versioning.WorkerDeploymentWorkflowIDPrefix + worker_versioning.WorkerDeploymentVersionDelimiter + "replay"
			if strings.Contains(filepath.Base(file), "version") {
				id = worker_versioning.WorkerDeploymentVersionWorkflowIDPrefix + worker_versioning.WorkerDeploymentVersionDelimiter + "replay"
			}

			sealed := sealedAs(t, v, via, id, true, history)
			require.NoError(t, replayer.ReplayWorkflowHistory(logger, cloneHistory(sealed)),
				"the history replays after the proxy has sealed it as a system run's")

			requireSameHistory(t, history, openedAs(t, v, via, id, sealed))
		})
	}
}
