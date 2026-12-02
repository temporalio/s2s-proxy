package proxy

import (
	"context"
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	apiproxy "go.temporal.io/api/proxy"
	replicationpb "go.temporal.io/api/replication/v1"
	schedulepb "go.temporal.io/api/schedule/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/proxy/pkg/codec"
	"go.temporal.io/server/api/historyservice/v1"
	schedulespb "go.temporal.io/server/api/schedule/v1"
	"go.temporal.io/server/common"
	"go.temporal.io/server/common/dynamicconfig"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/log/tag"
	"go.temporal.io/server/tests/testcore"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/temporalio/s2s-proxy/config"
	s2sproxy "github.com/temporalio/s2s-proxy/proxy"
)

const (
	scheduleWorkflowIDPrefix = "temporal-sys-scheduler:"
	scheduleMemoInfoKey      = "ScheduleInfo"
	customerMemoKey          = "customer-memo"
)

// ScheduleEncryptionTestSuite runs a V1 schedule across two real clusters where
// only one side is encrypted, the way a customer cluster replicates to Cloud:
// cluster A is the customer's and holds plaintext, and the proxy in front of it
// has the keys, so it seals what goes to cluster B and opens what comes back.
// Cluster B, Cloud, only ever holds sealed customer data, but its own scheduler
// worker has to run the schedule after failover.
type ScheduleEncryptionTestSuite struct {
	suite.Suite
	*require.Assertions

	logger log.Logger

	clusterA *testcore.TestCluster
	clusterB *testcore.TestCluster
	proxyA   *s2sproxy.Proxy
	proxyB   *s2sproxy.Proxy

	namespace string
	startTime time.Time

	// sentinels is history.enableCHASMSchedulerSentinels: on by default from
	// server 1.32, off in 1.31. With it on, creating a V1 schedule also writes
	// a CHASM sentinel, opaque state that only crosses with allowOpaque.
	sentinels   bool
	allowOpaque bool

	// parentAssertions are the test's, while a check has its own.
	parentAssertions *require.Assertions
}

func TestScheduleEncryptionTestSuite(t *testing.T) {
	for name, s := range map[string]*ScheduleEncryptionTestSuite{
		"Server132Defaults": {sentinels: true, allowOpaque: true},
		"Server131Defaults": {sentinels: false, allowOpaque: false},
	} {
		t.Run(name, func(t *testing.T) { suite.Run(t, s) })
	}
}

func (s *ScheduleEncryptionTestSuite) SetupSuite() {
	s.Assertions = require.New(s.T())
	s.logger = log.NewTestLogger()
	s.startTime = time.Now()

	s.clusterA = createCluster(s.logger, s.T(), "cluster-a", 1, 1, 1)
	s.clusterB = createCluster(s.logger, s.T(), "cluster-b", 1, 2, 1)
	for _, c := range []*testcore.TestCluster{s.clusterA, s.clusterB} {
		// Keep schedules on the V1 workflow: no CHASM creation or migration.
		c.OverrideDynamicConfig(s.T(), dynamicconfig.EnableCHASMSchedulerCreation, false)
		c.OverrideDynamicConfig(s.T(), dynamicconfig.EnableCHASMSchedulerMigration, false)
		c.OverrideDynamicConfig(s.T(), dynamicconfig.EnableCHASMSchedulerSentinels, s.sentinels)
	}

	outboundA := GetLocalhostAddress()
	outboundB := GetLocalhostAddress()
	mux := GetLocalhostAddress()

	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	encrypt := func(c *config.ClusterConnConfig) {
		c.EncryptionConfig = config.EncryptionConfig{
			Enabled:              true,
			Failures:             true,
			NamespaceBinding:     config.NamespaceBindingOff,
			AllowOpaquePlaintext: s.allowOpaque,
			Default: &config.KeyPolicy{
				URI:      "testing://" + key,
				Duration: time.Hour,
			},
		}
	}

	s.proxyA = createProxy(s.logger, s.T(), "proxy-a", "", outboundA, mux, s.clusterA, config.ConnTypeMuxClient, config.ShardCountConfig{}, "", "", 0, nil, nil, encrypt)
	s.proxyB = createProxy(s.logger, s.T(), "proxy-b", "", outboundB, mux, s.clusterB, config.ConnTypeMuxServer, config.ShardCountConfig{}, "", "", 0, nil, nil)

	time.Sleep(10 * time.Second) //nolint:forbidigo // proxies connecting, as in the replication suite

	configureRemoteCluster(s.logger, s.T(), s.clusterA, s.clusterB.ClusterName(), outboundA)
	configureRemoteCluster(s.logger, s.T(), s.clusterB, s.clusterA.ClusterName(), outboundB)
	waitForReplicationReady(s.logger, s.T(), s.clusterA, s.clusterB)

	s.namespace = s.registerGlobalNamespace()
	s.waitForSynced()
}

// SetupSubTest binds the assertions to each check, so a failed one stops only
// that check and the rest of the run still reports.
func (s *ScheduleEncryptionTestSuite) SetupSubTest() {
	s.parentAssertions = s.Assertions
	s.Assertions = require.New(s.T())
}

// TearDownSubTest binds the assertions back to the test. It runs before the
// suite's T is, so it restores what SetupSubTest saved.
func (s *ScheduleEncryptionTestSuite) TearDownSubTest() { s.Assertions = s.parentAssertions }

func (s *ScheduleEncryptionTestSuite) TearDownSuite() {
	if s.namespace != "" {
		s.deglobalize()
	}
	removeRemoteCluster(s.logger, s.T(), s.clusterA, s.clusterB.ClusterName())
	removeRemoteCluster(s.logger, s.T(), s.clusterB, s.clusterA.ClusterName())
	s.NoError(s.clusterA.TearDownCluster())
	s.NoError(s.clusterB.TearDownCluster())
	s.proxyA.Stop()
	s.proxyB.Stop()
}

func (s *ScheduleEncryptionTestSuite) TestV1ScheduleAcrossFailover() {
	ctx := context.Background()
	clientA, clientB := s.clusterA.FrontendClient(), s.clusterB.FrontendClient()
	scheduleID := "sched-" + common.GenerateRandomString(6)
	schedulerWF := scheduleWorkflowIDPrefix + scheduleID

	// Created on the customer cluster directly, so everything in it is
	// plaintext: what a schedule from before the proxy looks like.
	_, err := clientA.CreateSchedule(ctx, &workflowservice.CreateScheduleRequest{
		Namespace:  s.namespace,
		ScheduleId: scheduleID,
		RequestId:  common.GenerateRandomString(16),
		Schedule: &schedulepb.Schedule{
			Spec: &schedulepb.ScheduleSpec{
				Interval: []*schedulepb.IntervalSpec{{Interval: durationpb.New(2 * time.Second)}},
			},
			Action: &schedulepb.ScheduleAction{
				Action: &schedulepb.ScheduleAction_StartWorkflow{
					StartWorkflow: &workflowpb.NewWorkflowExecutionInfo{
						WorkflowId:   "sched-wf-" + scheduleID,
						WorkflowType: &commonpb.WorkflowType{Name: "scheduled-workflow"},
						TaskQueue:    &taskqueuepb.TaskQueue{Name: "no-worker-tq", Kind: enumspb.TASK_QUEUE_KIND_NORMAL},
						Input:        jsonPayloads("secret-action-input"),
						// The rest of the action is the user's too, and is sealed with the input.
						Memo:   &commonpb.Memo{Fields: map[string]*commonpb.Payload{"action-memo": jsonPayload("secret-action-memo")}},
						Header: &commonpb.Header{Fields: map[string]*commonpb.Payload{"action-header": jsonPayload("secret-action-header")}},
						// Nothing runs these, so they time out, and the scheduler's
						// watcher reports each one's failure back to it.
						WorkflowRunTimeout: durationpb.New(3 * time.Second),
					},
				},
			},
			Policies: &schedulepb.SchedulePolicies{OverlapPolicy: enumspb.SCHEDULE_OVERLAP_POLICY_SKIP},
		},
		Memo: &commonpb.Memo{Fields: map[string]*commonpb.Payload{customerMemoKey: jsonPayload("secret-memo")}},
	})
	s.NoError(err)

	s.waitForActions(clientA, scheduleID, 2, "the schedule fires on the customer cluster")
	s.waitForSynced()
	s.T().Logf("%s synced before failover", time.Now().Format(time.RFC3339Nano))

	s.Run("cluster B holds the scheduler's state readable and the customer's data sealed", func() {
		events := s.history(clientB, schedulerWF)
		started := events[0].GetWorkflowExecutionStartedEventAttributes()

		args := decodeScheduleArgs(s.T(), started.GetInput())
		s.Equal(scheduleID, args.GetState().GetScheduleId())
		action := args.GetSchedule().GetAction().GetStartWorkflow()
		s.True(isSealedPayload(action.GetInput().GetPayloads()[0]), "action input sealed inside the scheduler's input")
		s.True(isSealedPayload(action.GetMemo().GetFields()["action-memo"]), "action memo sealed inside the scheduler's input")
		s.True(isSealedPayload(action.GetHeader().GetFields()["action-header"]), "action header sealed inside the scheduler's input")

		memo := started.GetMemo().GetFields()
		s.True(isSealedPayload(memo[customerMemoKey]), "customer memo sealed")
		if info, ok := memo[scheduleMemoInfoKey]; ok {
			s.False(isSealedPayload(info), "ScheduleInfo readable")
		}

		s.Empty(sealedIn(s.T(), events, customerMemoKey), "nothing else in the scheduler's history is sealed")
	})

	s.Run("cluster B holds the scheduled workflows' input sealed", func() {
		wf := s.recentWorkflowID(clientA, scheduleID)
		events := s.history(clientB, wf)
		s.True(isSealedPayload(events[0].GetWorkflowExecutionStartedEventAttributes().GetInput().GetPayloads()[0]))
	})

	before := s.describe(clientA, scheduleID).GetInfo().GetActionCount()
	failoverAt := time.Now()
	s.failover(s.clusterB.ClusterName())

	s.Run("both clusters hold the scheduler's state readable at failover", func() {
		s.Empty(sealedIn(s.T(), s.history(clientA, schedulerWF), ""), "nothing in the scheduler's history is sealed on cluster A")
		s.Empty(sealedIn(s.T(), s.history(clientB, schedulerWF), customerMemoKey), "nothing else in the scheduler's history is sealed on cluster B")
	})

	s.T().Logf("%s failed over to B", time.Now().Format(time.RFC3339Nano))
	s.Run("the schedule keeps firing on cluster B", func() {
		defer func() {
			if s.T().Failed() {
				s.dumpHistory("A", clientA, schedulerWF)
				s.dumpHistory("B", clientB, schedulerWF)
			}
		}()
		s.waitForActions(clientB, scheduleID, before+2, "the schedule fires on cluster B after failover")
		s.NoWorkflowTaskFailures(clientB, schedulerWF)

		wf := s.workflowStartedAfter(clientB, scheduleID, failoverAt)
		events := s.history(clientB, wf)
		s.True(isSealedPayload(events[0].GetWorkflowExecutionStartedEventAttributes().GetInput().GetPayloads()[0]),
			"a workflow the scheduler starts on cluster B gets the sealed input")

		s.Eventually(func() bool {
			resp, err := clientB.ListSchedules(ctx, &workflowservice.ListSchedulesRequest{Namespace: s.namespace})
			if err != nil {
				return false
			}
			for _, e := range resp.GetSchedules() {
				if e.GetScheduleId() == scheduleID {
					return e.GetInfo() != nil
				}
			}
			return false
		}, 30*time.Second, time.Second, "ListSchedules on cluster B shows the schedule's info")
	})

	before = s.describe(clientB, scheduleID).GetInfo().GetActionCount()
	failbackAt := time.Now()
	s.failover(s.clusterA.ClusterName())

	s.Run("after failback cluster A holds only plaintext and keeps firing", func() {
		s.waitForActions(clientA, scheduleID, before+2, "the schedule fires on cluster A after failback")
		s.NoWorkflowTaskFailures(clientA, schedulerWF)

		events := s.history(clientA, schedulerWF)
		s.Empty(sealedIn(s.T(), events, ""), "nothing in the scheduler's history is sealed on cluster A")
		s.Equal(`"secret-memo"`, string(events[0].GetWorkflowExecutionStartedEventAttributes().GetMemo().GetFields()[customerMemoKey].GetData()))
		for _, e := range events {
			if in := e.GetWorkflowExecutionStartedEventAttributes().GetInput(); in != nil {
				action := decodeScheduleArgs(s.T(), in).GetSchedule().GetAction().GetStartWorkflow()
				s.Equal(`"secret-action-input"`, string(action.GetInput().GetPayloads()[0].GetData()))
				s.Equal(`"secret-action-memo"`, string(action.GetMemo().GetFields()["action-memo"].GetData()))
				s.Equal(`"secret-action-header"`, string(action.GetHeader().GetFields()["action-header"].GetData()))
			}
		}

		// Started on B while it was active, replicated back and opened.
		wf := s.workflowStartedBetween(clientA, scheduleID, failoverAt, failbackAt)
		input := s.history(clientA, wf)[0].GetWorkflowExecutionStartedEventAttributes().GetInput().GetPayloads()[0]
		s.Equal(`"secret-action-input"`, string(input.GetData()))
	})
}

func (s *ScheduleEncryptionTestSuite) registerGlobalNamespace() string {
	ctx := context.Background()
	ns := "sched-enc-" + common.GenerateRandomString(8)

	_, err := s.clusterA.FrontendClient().RegisterNamespace(ctx, &workflowservice.RegisterNamespaceRequest{
		Namespace:         ns,
		IsGlobalNamespace: true,
		Clusters: []*replicationpb.ClusterReplicationConfig{
			{ClusterName: s.clusterA.ClusterName()},
			{ClusterName: s.clusterB.ClusterName()},
		},
		ActiveClusterName:                s.clusterA.ClusterName(),
		WorkflowExecutionRetentionPeriod: durationpb.New(24 * time.Hour),
	})
	s.NoError(err)

	s.Eventually(func() bool {
		resp, err := s.clusterB.FrontendClient().DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{Namespace: ns})
		return err == nil && resp.GetIsGlobalNamespace()
	}, 10*time.Second, 200*time.Millisecond, "namespace did not replicate")
	time.Sleep(2 * testcore.NamespaceCacheRefreshInterval) //nolint:forbidigo

	return ns
}

// deglobalize takes cluster B out of the namespace, which the server requires
// before the remote cluster can be removed. The test leaves it active on A.
func (s *ScheduleEncryptionTestSuite) deglobalize() {
	ctx := context.Background()
	_, err := s.clusterA.FrontendClient().UpdateNamespace(ctx, &workflowservice.UpdateNamespaceRequest{
		Namespace: s.namespace,
		ReplicationConfig: &replicationpb.NamespaceReplicationConfig{
			Clusters: []*replicationpb.ClusterReplicationConfig{{ClusterName: s.clusterA.ClusterName()}},
		},
	})
	if err != nil {
		s.logger.Warn("Failed to deglobalize namespace", tag.Error(err))
		return
	}

	s.Eventually(func() bool {
		for _, c := range []*testcore.TestCluster{s.clusterA, s.clusterB} {
			resp, err := c.FrontendClient().DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{Namespace: s.namespace})
			if err != nil || len(resp.GetReplicationConfig().GetClusters()) != 1 {
				return false
			}
		}
		return true
	}, 10*time.Second, 200*time.Millisecond, "namespace deglobalization not propagated")
}

func (s *ScheduleEncryptionTestSuite) failover(target string) {
	ctx := context.Background()
	s.waitForSynced()

	_, err := s.clusterA.FrontendClient().UpdateNamespace(ctx, &workflowservice.UpdateNamespaceRequest{
		Namespace:         s.namespace,
		ReplicationConfig: &replicationpb.NamespaceReplicationConfig{ActiveClusterName: target},
	})
	if err != nil {
		// Once B is active, A forwards nothing; fail over through B.
		_, err = s.clusterB.FrontendClient().UpdateNamespace(ctx, &workflowservice.UpdateNamespaceRequest{
			Namespace:         s.namespace,
			ReplicationConfig: &replicationpb.NamespaceReplicationConfig{ActiveClusterName: target},
		})
	}
	s.NoError(err, "failover to %s", target)

	s.Eventually(func() bool {
		for _, c := range []*testcore.TestCluster{s.clusterA, s.clusterB} {
			resp, err := c.FrontendClient().DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{Namespace: s.namespace})
			if err != nil || resp.GetReplicationConfig().GetActiveClusterName() != target {
				return false
			}
		}
		return true
	}, 30*time.Second, 200*time.Millisecond, "failover to %s not propagated", target)
	time.Sleep(2 * testcore.NamespaceCacheRefreshInterval) //nolint:forbidigo

	s.logger.Info("Failed over", tag.NewStringTag("namespace", s.namespace), tag.NewStringTag("active", target))
}

// waitForSynced waits for every replication task each cluster has to be acked
// by the other.
func (s *ScheduleEncryptionTestSuite) waitForSynced() {
	for _, pair := range [][2]*testcore.TestCluster{{s.clusterA, s.clusterB}, {s.clusterB, s.clusterA}} {
		source, target := pair[0], pair[1].ClusterName()
		s.Eventually(func() bool {
			resp, err := source.HistoryClient().GetReplicationStatus(context.Background(), &historyservice.GetReplicationStatusRequest{})
			if err != nil || len(resp.GetShards()) == 0 {
				return false
			}
			for _, shard := range resp.GetShards() {
				if shard.GetMaxReplicationTaskId() <= 0 {
					continue
				}
				remote := shard.GetRemoteClusters()[target]
				if remote == nil || remote.GetAckedTaskId() < shard.GetMaxReplicationTaskId() {
					return false
				}
			}
			return true
		}, 60*time.Second, 500*time.Millisecond, "%s not synced to %s", source.ClusterName(), target)
	}
}

func (s *ScheduleEncryptionTestSuite) describe(client workflowservice.WorkflowServiceClient, scheduleID string) *workflowservice.DescribeScheduleResponse {
	resp, err := client.DescribeSchedule(context.Background(), &workflowservice.DescribeScheduleRequest{Namespace: s.namespace, ScheduleId: scheduleID})
	s.NoError(err)
	return resp
}

func (s *ScheduleEncryptionTestSuite) waitForActions(client workflowservice.WorkflowServiceClient, scheduleID string, want int64, msg string) {
	// Bound to the current subtest, unlike s.Assertions, so a failure stops
	// only the subtest, and its deferred diagnostics run.
	require.Eventually(s.T(), func() bool {
		resp, err := client.DescribeSchedule(context.Background(), &workflowservice.DescribeScheduleRequest{Namespace: s.namespace, ScheduleId: scheduleID})
		if err != nil {
			s.logger.Info("DescribeSchedule failed", tag.Error(err))
			return false
		}
		return resp.GetInfo().GetActionCount() >= want
	}, 90*time.Second, time.Second, msg)
}

// recentWorkflowID returns the workflow the schedule started most recently.
func (s *ScheduleEncryptionTestSuite) recentWorkflowID(client workflowservice.WorkflowServiceClient, scheduleID string) string {
	actions := s.describe(client, scheduleID).GetInfo().GetRecentActions()
	s.NotEmpty(actions)
	return actions[len(actions)-1].GetStartWorkflowResult().GetWorkflowId()
}

func (s *ScheduleEncryptionTestSuite) workflowStartedAfter(client workflowservice.WorkflowServiceClient, scheduleID string, after time.Time) string {
	return s.workflowStartedBetween(client, scheduleID, after, time.Now().Add(time.Hour))
}

// workflowStartedBetween returns a workflow the schedule started between from
// and to, by its recent actions.
func (s *ScheduleEncryptionTestSuite) workflowStartedBetween(client workflowservice.WorkflowServiceClient, scheduleID string, from, to time.Time) string {
	for _, a := range s.describe(client, scheduleID).GetInfo().GetRecentActions() {
		at := a.GetActualTime().AsTime()
		if at.After(from) && at.Before(to) {
			return a.GetStartWorkflowResult().GetWorkflowId()
		}
	}
	s.FailNow("no workflow started in the window", "from %v to %v", from, to)
	return ""
}

// history returns every event of the current run of workflowID, as client's
// cluster stores it.
func (s *ScheduleEncryptionTestSuite) history(client workflowservice.WorkflowServiceClient, workflowID string) []*historypb.HistoryEvent {
	var events []*historypb.HistoryEvent
	var token []byte
	for {
		resp, err := client.GetWorkflowExecutionHistory(context.Background(), &workflowservice.GetWorkflowExecutionHistoryRequest{
			Namespace:     s.namespace,
			Execution:     &commonpb.WorkflowExecution{WorkflowId: workflowID},
			NextPageToken: token,
		})
		s.NoError(err, "history of %s", workflowID)
		events = append(events, resp.GetHistory().GetEvents()...)
		if token = resp.GetNextPageToken(); len(token) == 0 {
			break
		}
	}
	s.NotEmpty(events)
	return events
}

// NoWorkflowTaskFailures requires workflowID's history to have no failed
// workflow tasks, which is what a scheduler that cannot read its own payloads
// leaves behind.
func (s *ScheduleEncryptionTestSuite) NoWorkflowTaskFailures(client workflowservice.WorkflowServiceClient, workflowID string) {
	for _, e := range s.history(client, workflowID) {
		s.NotEqual(enumspb.EVENT_TYPE_WORKFLOW_TASK_FAILED, e.GetEventType(),
			"workflow task failed: %v", e.GetWorkflowTaskFailedEventAttributes().GetFailure())
	}
}

// dumpHistory logs every event of workflowID's current run on one cluster,
// with the encoding of each payload, for diagnosing a failed run.
func (s *ScheduleEncryptionTestSuite) dumpHistory(name string, client workflowservice.WorkflowServiceClient, workflowID string) {
	desc, err := client.DescribeWorkflowExecution(context.Background(), &workflowservice.DescribeWorkflowExecutionRequest{
		Namespace: s.namespace,
		Execution: &commonpb.WorkflowExecution{WorkflowId: workflowID},
	})
	if err != nil {
		s.T().Logf("cluster %s: describe %s: %v", name, workflowID, err)
		return
	}
	s.T().Logf("cluster %s: run %s, status %s, pending workflow task %v",
		name, desc.GetWorkflowExecutionInfo().GetExecution().GetRunId(), desc.GetWorkflowExecutionInfo().GetStatus(), desc.GetPendingWorkflowTask())

	resp, err := client.GetWorkflowExecutionHistory(context.Background(), &workflowservice.GetWorkflowExecutionHistoryRequest{
		Namespace: s.namespace,
		Execution: &commonpb.WorkflowExecution{WorkflowId: workflowID},
	})
	if err != nil {
		s.T().Logf("cluster %s: history: %v", name, err)
		return
	}
	for _, e := range resp.GetHistory().GetEvents() {
		var encs []string
		_ = apiproxy.VisitPayloads(context.Background(), e, apiproxy.VisitPayloadsOptions{
			Visitor: func(ctx *apiproxy.VisitPayloadsContext, ps []*commonpb.Payload) ([]*commonpb.Payload, error) {
				for _, p := range ps {
					encs = append(encs, fmt.Sprintf("%T:%s", ctx.Parent, p.GetMetadata()["encoding"]))
				}
				return ps, nil
			},
		})
		s.T().Logf("cluster %s: %s event %d %s %v %v", name, e.GetEventTime().AsTime().Format(time.RFC3339Nano), e.GetEventId(), e.GetEventType(), e.GetMarkerRecordedEventAttributes().GetMarkerName(), encs)
		for key, ps := range e.GetMarkerRecordedEventAttributes().GetDetails() {
			for _, p := range ps.GetPayloads() {
				s.T().Logf("cluster %s:   marker %q: %s %q", name, key, p.GetMetadata()["encoding"], string(p.GetData()))
			}
		}
		if f := e.GetWorkflowTaskFailedEventAttributes(); f != nil {
			s.T().Logf("cluster %s:   failure %s: %s", name, f.GetCause(), f.GetFailure().GetMessage())
		}
	}
}

func jsonPayload(s string) *commonpb.Payload {
	return &commonpb.Payload{
		Metadata: map[string][]byte{"encoding": []byte("json/plain")},
		Data:     fmt.Appendf(nil, "%q", s),
	}
}

func jsonPayloads(s string) *commonpb.Payloads {
	return &commonpb.Payloads{Payloads: []*commonpb.Payload{jsonPayload(s)}}
}

func isSealedPayload(p *commonpb.Payload) bool {
	return string(p.GetMetadata()["encoding"]) == codec.EncryptionEncoding
}

// decodeScheduleArgs requires ps to be a StartScheduleArgs the scheduler can
// read.
func decodeScheduleArgs(t *testing.T, ps *commonpb.Payloads) *schedulespb.StartScheduleArgs {
	t.Helper()

	p := ps.GetPayloads()[0]
	require.Equal(t, "binary/protobuf", string(p.GetMetadata()["encoding"]), "scheduler input is readable")
	args := &schedulespb.StartScheduleArgs{}
	require.NoError(t, proto.Unmarshal(p.GetData(), args))
	return args
}

// sealedIn describes every sealed payload in events, apart from the memo entry
// named except, by the event holding it.
func sealedIn(t *testing.T, events []*historypb.HistoryEvent, except string) []string {
	t.Helper()

	var found []string
	for _, e := range events {
		err := apiproxy.VisitPayloads(context.Background(), e, apiproxy.VisitPayloadsOptions{
			Visitor: func(ctx *apiproxy.VisitPayloadsContext, ps []*commonpb.Payload) ([]*commonpb.Payload, error) {
				if memo, ok := ctx.Parent.(*commonpb.Memo); ok && except != "" && len(ps) == 1 && memo.GetFields()[except] == ps[0] {
					return ps, nil
				}
				for _, p := range ps {
					if isSealedPayload(p) {
						found = append(found, fmt.Sprintf("event %d %s in %T", e.GetEventId(), e.GetEventType(), ctx.Parent))
					}
				}
				return ps, nil
			},
		})
		require.NoError(t, err)
	}
	return found
}
