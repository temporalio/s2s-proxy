package interceptor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	computepb "go.temporal.io/api/compute/v1"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/errordetails/v1"
	"go.temporal.io/api/failure/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/api/proxy"
	"go.temporal.io/proxy/pkg/crypto"
	"go.temporal.io/sdk/converter"
	adminservice "go.temporal.io/server/api/adminservice/v1"
	deploymentspb "go.temporal.io/server/api/deployment/v1"
	persistence "go.temporal.io/server/api/persistence/v1"
	replication "go.temporal.io/server/api/replication/v1"
	schedulespb "go.temporal.io/server/api/schedule/v1"
	"go.temporal.io/server/common/primitives"
	"go.temporal.io/server/service/history/tasks"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/temporalio/s2s-proxy/config"
)

// recordingObserver remembers what it was told, as "kind path".
type recordingObserver struct {
	mu               sync.Mutex
	passed, rejected []string
}

func (o *recordingObserver) OpaquePassed(kind, path string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.passed = append(o.passed, kind+" "+path)
}

func (o *recordingObserver) OpaqueRejected(kind, path string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.rejected = append(o.rejected, kind+" "+path)
}

func TestNewAdminEncryptor(t *testing.T) {
	t.Run("encryption enabled without a vault is refused", func(t *testing.T) {
		e, err := NewAdminEncryptor(AdminEncryptorConfig{EncryptorConfig: EncryptorConfig{Enabled: true}})
		require.Nil(t, e)
		require.ErrorContains(t, err, "encryption requires a vault")
	})

	t.Run("no vault does nothing", func(t *testing.T) {
		e := requireAdminEncryptor(t, AdminEncryptorConfig{})
		reply := dlqReply(activityTask(payloads("plain")))

		require.NoError(t, adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error { return nil }))
		require.Equal(t, []string{"plain"}, data(activityDetails(reply)))
	})
}

func TestAdminEncryptorUnaryRoundTrip(t *testing.T) {
	v := &fakeVault{}
	e := requireAdminEncryptor(t, adminConfig(v))

	reply := dlqReply(activityTask(sealed(t, "from-peer")))
	require.NoError(t, adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error { return nil }))

	require.Zero(t, sealedCount(activityDetails(reply)), "responses are opened")
	require.Equal(t, []string{"from-peer"}, data(activityDetails(reply)))
}

func TestAdminEncryptorSealsUnderTheReplicationNamespace(t *testing.T) {
	v := &fakeVault{}
	e := requireAdminEncryptor(t, reverseConfig(v))

	// A namespace on the context, as StampNamespace may leave one, must not
	// pick the key: admin traffic always seals under the replication namespace.
	ctx := context.WithValue(t.Context(), NamespaceKey, "some-namespace")
	reply := dlqReply(activityTask(payloads("a", "b")))

	require.NoError(t, adminCallWith(ctx, e.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error { return nil }))
	require.Equal(t, []string{config.ReplicationKeyNamespace, config.ReplicationKeyNamespace}, v.namespaces())
}

func TestAdminEncryptorReverse(t *testing.T) {
	// The client facing the local cluster: what the local cluster returns is
	// sealed on its way to the peer.
	v := &fakeVault{}
	e := requireAdminEncryptor(t, reverseConfig(v))

	reply := dlqReply(activityTask(payloads("local")))
	require.NoError(t, adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error { return nil }))

	require.Equal(t, 1, sealedCount(activityDetails(reply)))
	require.NotContains(t, data(activityDetails(reply)), "local")
}

func TestAdminEncryptorMixedPayloads(t *testing.T) {
	// History replicated back from Cloud: some payloads were sealed by the
	// workflow path under a namespace key, others were never sealed.
	v := &fakeVault{}
	e := requireAdminEncryptor(t, reverseConfig(v))

	mixed := &common.Payloads{Payloads: append(sealed(t, "already").Payloads, payloads("plain").Payloads...)}
	reply := dlqReply(activityTask(mixed))

	require.NoError(t, adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error { return nil }))
	require.Equal(t, 2, sealedCount(activityDetails(reply)))
	require.Equal(t, []string{config.ReplicationKeyNamespace}, v.namespaces(), "only the plaintext payload is sealed")

	// And the peer opens both.
	opener := requireAdminEncryptor(t, adminConfig(&fakeVault{}))
	require.NoError(t, adminCall(t, opener.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error { return nil }))
	require.Equal(t, []string{"already", "plain"}, data(activityDetails(reply)))
}

func TestAdminEncryptorLeavesRoutingInfoAlone(t *testing.T) {
	e := requireAdminEncryptor(t, reverseConfig(&fakeVault{}))

	task := activityTask(payloads("x"))
	task.RawTaskInfo = &persistence.ReplicationTaskInfo{NamespaceId: "ns-id", WorkflowId: "wf-id"}
	want := proto.Clone(task.RawTaskInfo)

	reply := dlqReply(task)
	require.NoError(t, adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error { return nil }))

	require.True(t, proto.Equal(want, reply.GetReplicationTasks()[0].GetRawTaskInfo()))
	require.Equal(t, 1, sealedCount(activityDetails(reply)), "the payload beside it was sealed")
}

func TestAdminEncryptorOpaque(t *testing.T) {
	hsm := func() *adminservice.GetDLQReplicationMessagesResponse {
		return dlqReply(hsmTask("hsm-state"))
	}

	t.Run("sealing refuses it by default", func(t *testing.T) {
		obs := &recordingObserver{}
		cfg := reverseConfig(&fakeVault{})
		cfg.Observer = obs
		e := requireAdminEncryptor(t, cfg)

		err := adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, hsm(), func() error { return nil })
		requireGenericVisitError(t, err, "allowOpaquePlaintext")
		require.NotContains(t, err.Error(), "hsm-state", "the data stays out of the error")
		require.Len(t, obs.rejected, 1)
		require.Empty(t, obs.passed)
	})

	t.Run("sealing lets it through when allowed", func(t *testing.T) {
		obs := &recordingObserver{}
		cfg := reverseConfig(&fakeVault{})
		cfg.AllowOpaquePlaintext = true
		cfg.Observer = obs
		e := requireAdminEncryptor(t, cfg)

		reply := hsm()
		require.NoError(t, adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error { return nil }))
		require.Equal(t, "hsm-state", string(reply.GetReplicationTasks()[0].GetSyncHsmAttributes().GetStateMachineNode().GetData()))
		require.Len(t, obs.passed, 1)
		require.Contains(t, obs.passed[0], "hsm ")
		require.Empty(t, obs.rejected)
	})

	t.Run("opening ignores it", func(t *testing.T) {
		obs := &recordingObserver{}
		cfg := adminConfig(&fakeVault{})
		cfg.Observer = obs
		e := requireAdminEncryptor(t, cfg)

		require.NoError(t, adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, hsm(), func() error { return nil }))
		require.Empty(t, obs.passed)
		require.Empty(t, obs.rejected)
	})
}

func TestAdminEncryptorVaultFailure(t *testing.T) {
	boom := errors.New("kms down")
	e := requireAdminEncryptor(t, AdminEncryptorConfig{EncryptorConfig: EncryptorConfig{Enabled: true, Vault: &fakeVault{sealErr: boom}}})

	// ImportWorkflowExecution carries history in its request, so sealing it
	// actually reaches the vault.
	req := &adminservice.ImportWorkflowExecutionRequest{
		HistoryBatches: []*common.DataBlob{eventBlob(t, payloads("x"))},
	}
	invoked := false

	err := adminCall(t, e.Unary, req, new(adminservice.ImportWorkflowExecutionResponse), func() error {
		invoked = true
		return nil
	})
	require.ErrorIs(t, err, boom)
	require.False(t, invoked, "nothing is sent when sealing fails")
}

func TestAdminEncryptorErrorDetails(t *testing.T) {
	e := requireAdminEncryptor(t, adminConfig(&fakeVault{}))

	st, err := status.New(codes.FailedPrecondition, "nope").WithDetails(&errordetails.QueryFailedFailure{
		Failure: &failure.Failure{FailureInfo: &failure.Failure_ApplicationFailureInfo{
			ApplicationFailureInfo: &failure.ApplicationFailureInfo{Details: sealed(t, "detail")},
		}},
	})
	require.NoError(t, err)

	got := adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, new(adminservice.ReapplyEventsResponse), func() error {
		return st.Err()
	})
	require.Equal(t, codes.FailedPrecondition, status.Code(got))

	details := status.Convert(got).Details()
	require.Len(t, details, 1)
	qf, ok := details[0].(*errordetails.QueryFailedFailure)
	require.True(t, ok)
	require.Equal(t, []string{"detail"}, data(qf.GetFailure().GetApplicationFailureInfo().GetDetails()))
}

func TestAdminEncryptorFailures(t *testing.T) {
	want := appFailure("secret message", "secret stack")
	want.Cause = appFailure("secret cause", "secret cause stack")
	clone := func() *failure.Failure { return proto.Clone(want).(*failure.Failure) }
	withFailures := func(cfg AdminEncryptorConfig) AdminEncryptorConfig {
		cfg.EncodeFailures = true
		return cfg
	}

	t.Run("failures in event blobs are sealed on the way out", func(t *testing.T) {
		e := requireAdminEncryptor(t, withFailures(adminConfig(&fakeVault{})))
		req := &adminservice.ImportWorkflowExecutionRequest{
			HistoryBatches: []*common.DataBlob{failedEventBlob(t, clone())},
		}

		require.NoError(t, adminCall(t, e.Unary, req, new(adminservice.ImportWorkflowExecutionResponse), func() error {
			f := failureInBlob(t, req.GetHistoryBatches()[0])
			requireFailureSealed(t, f)
			requireFailureSealed(t, f.GetCause())
			return nil
		}))
	})

	t.Run("failures in event blobs from the peer are restored", func(t *testing.T) {
		// Reverse opens requests: the peer's history arriving for the local cluster.
		e := requireAdminEncryptor(t, reverseConfig(&fakeVault{}))
		req := &adminservice.ImportWorkflowExecutionRequest{
			HistoryBatches: []*common.DataBlob{failedEventBlob(t, sealedFailure(t, want))},
		}

		require.NoError(t, adminCall(t, e.Unary, req, new(adminservice.ImportWorkflowExecutionResponse), func() error {
			got := failureInBlob(t, req.GetHistoryBatches()[0])
			require.True(t, proto.Equal(want, got), "local cluster got %v", got)
			return nil
		}))
	})

	t.Run("failures in replication tasks round trip", func(t *testing.T) {
		sealer := requireAdminEncryptor(t, withFailures(reverseConfig(&fakeVault{})))
		reply := dlqReply(failedActivityTask(clone()))
		require.NoError(t, adminCall(t, sealer.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error { return nil }))

		onWire := reply.GetReplicationTasks()[0].GetSyncActivityTaskAttributes().GetLastFailure()
		requireFailureSealed(t, onWire)
		requireFailureSealed(t, onWire.GetCause())

		opener := requireAdminEncryptor(t, adminConfig(&fakeVault{}))
		back := dlqReply(failedActivityTask(onWire))
		require.NoError(t, adminCall(t, opener.Unary, &adminservice.ReapplyEventsRequest{}, back, func() error { return nil }))

		got := back.GetReplicationTasks()[0].GetSyncActivityTaskAttributes().GetLastFailure()
		require.True(t, proto.Equal(want, got), "got %v", got)
	})

	t.Run("flag off leaves failures in plaintext", func(t *testing.T) {
		e := requireAdminEncryptor(t, reverseConfig(&fakeVault{}))
		reply := dlqReply(failedActivityTask(clone()))
		require.NoError(t, adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error { return nil }))

		got := reply.GetReplicationTasks()[0].GetSyncActivityTaskAttributes().GetLastFailure()
		require.True(t, proto.Equal(want, got), "got %v", got)
	})

	t.Run("streams seal and restore", func(t *testing.T) {
		sealer := requireAdminEncryptor(t, withFailures(reverseConfig(&fakeVault{})))
		cs := openStream(t, sealer, &fakeClientStream{ctx: t.Context(), err: io.EOF,
			recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(failedActivityTask(clone()))}})

		sealedMsg := new(adminservice.StreamWorkflowReplicationMessagesResponse)
		require.NoError(t, cs.RecvMsg(sealedMsg))
		requireFailureSealed(t, sealedMsg.GetMessages().GetReplicationTasks()[0].GetSyncActivityTaskAttributes().GetLastFailure())

		opener := requireAdminEncryptor(t, adminConfig(&fakeVault{}))
		cs = openStream(t, opener, &fakeClientStream{ctx: t.Context(), err: io.EOF,
			recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{sealedMsg}})

		got := new(adminservice.StreamWorkflowReplicationMessagesResponse)
		require.NoError(t, cs.RecvMsg(got))
		lf := got.GetMessages().GetReplicationTasks()[0].GetSyncActivityTaskAttributes().GetLastFailure()
		require.True(t, proto.Equal(want, lf), "got %v", lf)
	})

	t.Run("failures in error details are restored", func(t *testing.T) {
		e := requireAdminEncryptor(t, adminConfig(&fakeVault{}))

		st, err := status.New(codes.FailedPrecondition, "nope").
			WithDetails(&errordetails.QueryFailedFailure{Failure: sealedFailure(t, want)})
		require.NoError(t, err)

		got := adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, new(adminservice.ReapplyEventsResponse), st.Err)
		require.Equal(t, codes.FailedPrecondition, status.Code(got))

		details := status.Convert(got).Details()
		require.Len(t, details, 1)
		qf, ok := details[0].(*errordetails.QueryFailedFailure)
		require.True(t, ok)
		require.True(t, proto.Equal(want, qf.GetFailure()), "got %v", qf.GetFailure())
	})

	t.Run("reverse seals failures in error details", func(t *testing.T) {
		e := requireAdminEncryptor(t, withFailures(reverseConfig(&fakeVault{})))

		st, err := status.New(codes.FailedPrecondition, "nope").
			WithDetails(&errordetails.QueryFailedFailure{Failure: clone()})
		require.NoError(t, err)

		got := adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, new(adminservice.ReapplyEventsResponse), st.Err)
		require.Equal(t, codes.FailedPrecondition, status.Code(got))

		details := status.Convert(got).Details()
		require.Len(t, details, 1)
		qf, ok := details[0].(*errordetails.QueryFailedFailure)
		require.True(t, ok)
		requireFailureSealed(t, qf.GetFailure())
		requireFailureSealed(t, qf.GetFailure().GetCause())
	})

	t.Run("failure encoding without encryption is refused", func(t *testing.T) {
		e, err := NewAdminEncryptor(AdminEncryptorConfig{EncryptorConfig: EncryptorConfig{Vault: &fakeVault{}, EncodeFailures: true}})
		require.Nil(t, e)
		require.ErrorContains(t, err, "failure encoding requires encryption")
	})
}

// failedActivityTask is a replication task carrying f as the activity's last
// failure.
func failedActivityTask(f *failure.Failure) *replication.ReplicationTask {
	return &replication.ReplicationTask{
		Attributes: &replication.ReplicationTask_SyncActivityTaskAttributes{
			SyncActivityTaskAttributes: &replication.SyncActivityTaskAttributes{LastFailure: f},
		},
	}
}

// failedEventBlob serializes one activity task failed event carrying f.
func failedEventBlob(t *testing.T, f *failure.Failure) *common.DataBlob {
	t.Helper()

	blob, err := serializer.SerializeEvents([]*history.HistoryEvent{{
		EventId:   1,
		EventType: enums.EVENT_TYPE_ACTIVITY_TASK_FAILED,
		Attributes: &history.HistoryEvent_ActivityTaskFailedEventAttributes{
			ActivityTaskFailedEventAttributes: &history.ActivityTaskFailedEventAttributes{Failure: f},
		},
	}})
	require.NoError(t, err)

	return blob
}

// failureInBlob returns the failure of the single event failedEventBlob wrote.
func failureInBlob(t *testing.T, blob *common.DataBlob) *failure.Failure {
	t.Helper()

	events, err := serializer.DeserializeEvents(blob)
	require.NoError(t, err)
	require.Len(t, events, 1)

	return events[0].GetActivityTaskFailedEventAttributes().GetFailure()
}

// activityTask is a replication task carrying details as activity heartbeat
// details, the simplest server-internal home for a Payloads.
func activityTask(details *common.Payloads) *replication.ReplicationTask {
	return &replication.ReplicationTask{
		Attributes: &replication.ReplicationTask_SyncActivityTaskAttributes{
			SyncActivityTaskAttributes: &replication.SyncActivityTaskAttributes{Details: details},
		},
	}
}

// hsmTask is a replication task carrying a state machine node, which the
// visitor reports as opaque.
func hsmTask(state string) *replication.ReplicationTask {
	return &replication.ReplicationTask{
		Attributes: &replication.ReplicationTask_SyncHsmAttributes{
			SyncHsmAttributes: &replication.SyncHSMAttributes{
				StateMachineNode: &persistence.StateMachineNode{Data: []byte(state)},
			},
		},
	}
}

func dlqReply(tasks ...*replication.ReplicationTask) *adminservice.GetDLQReplicationMessagesResponse {
	return &adminservice.GetDLQReplicationMessagesResponse{ReplicationTasks: tasks}
}

// activityDetails returns the details of the first task in r.
func activityDetails(r *adminservice.GetDLQReplicationMessagesResponse) *common.Payloads {
	return r.GetReplicationTasks()[0].GetSyncActivityTaskAttributes().GetDetails()
}

// eventBlob serializes one workflow started event whose input is ps.
func eventBlob(t *testing.T, ps *common.Payloads) *common.DataBlob {
	t.Helper()

	blob, err := serializer.SerializeEvents([]*history.HistoryEvent{{
		EventId:   1,
		EventType: enums.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
		Attributes: &history.HistoryEvent_WorkflowExecutionStartedEventAttributes{
			WorkflowExecutionStartedEventAttributes: &history.WorkflowExecutionStartedEventAttributes{Input: ps},
		},
	}})
	require.NoError(t, err)

	return blob
}

func adminConfig(v Vault) AdminEncryptorConfig {
	return AdminEncryptorConfig{EncryptorConfig: EncryptorConfig{Enabled: true, Vault: v}}
}

// reverseConfig is the config of the client facing the local cluster, which
// seals responses.
func reverseConfig(v Vault) AdminEncryptorConfig {
	return AdminEncryptorConfig{EncryptorConfig: EncryptorConfig{Enabled: true, Vault: v, Reverse: true}}
}

func requireAdminEncryptor(t *testing.T, cfg AdminEncryptorConfig) *AdminEncryptor {
	t.Helper()

	e, err := NewAdminEncryptor(cfg)
	require.NoError(t, err)
	require.NotNil(t, e)

	return e
}

func adminCall(t *testing.T, unary grpc.UnaryClientInterceptor, req, reply any, invoke func() error) error {
	t.Helper()
	return adminCallWith(t.Context(), unary, req, reply, invoke)
}

func adminCallWith(ctx context.Context, unary grpc.UnaryClientInterceptor, req, reply any, invoke func() error) error {
	return unary(ctx, "/temporal.server.api.adminservice.v1.AdminService/Test", req, reply, nil,
		func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
			return invoke()
		},
	)
}

// fakeClientStream hands out queued messages from RecvMsg and records what
// SendMsg was given.
type fakeClientStream struct {
	grpc.ClientStream
	ctx  context.Context
	recv []*adminservice.StreamWorkflowReplicationMessagesResponse
	err  error // returned once recv is drained
	sent []proto.Message
}

func (s *fakeClientStream) Context() context.Context { return s.ctx }

func (s *fakeClientStream) SendMsg(m any) error {
	s.sent = append(s.sent, proto.Clone(m.(proto.Message)))
	return nil
}

func (s *fakeClientStream) RecvMsg(m any) error {
	if len(s.recv) == 0 {
		return s.err
	}

	next := s.recv[0]
	s.recv = s.recv[1:]
	proto.Merge(m.(proto.Message), next)
	return nil
}

func TestAdminEncryptorStream(t *testing.T) {
	t.Run("received tasks are opened", func(t *testing.T) {
		e := requireAdminEncryptor(t, adminConfig(&fakeVault{}))
		cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF,
			recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(activityTask(sealed(t, "from-peer")))}})

		got := new(adminservice.StreamWorkflowReplicationMessagesResponse)
		require.NoError(t, cs.RecvMsg(got))
		require.Equal(t, []string{"from-peer"}, data(streamDetails(got)))
	})

	t.Run("reverse seals received tasks", func(t *testing.T) {
		v := &fakeVault{}
		e := requireAdminEncryptor(t, reverseConfig(v))
		cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF,
			recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(activityTask(payloads("local")))}})

		got := new(adminservice.StreamWorkflowReplicationMessagesResponse)
		require.NoError(t, cs.RecvMsg(got))
		require.Equal(t, 1, sealedCount(streamDetails(got)))
		require.Equal(t, []string{config.ReplicationKeyNamespace}, v.namespaces())
	})

	t.Run("EOF comes through as EOF", func(t *testing.T) {
		e := requireAdminEncryptor(t, adminConfig(&fakeVault{}))
		cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF})

		err := cs.RecvMsg(new(adminservice.StreamWorkflowReplicationMessagesResponse))
		require.Same(t, io.EOF, err) //nolint:errorlint // identity is the point: callers compare with ==
	})

	t.Run("a failed visit fails RecvMsg", func(t *testing.T) {
		e := requireAdminEncryptor(t, reverseConfig(&fakeVault{}))
		cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF,
			recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(hsmTask("x"))}})

		err := cs.RecvMsg(new(adminservice.StreamWorkflowReplicationMessagesResponse))
		require.Equal(t, codes.Internal, status.Code(err))
	})

	t.Run("acks pass through unchanged", func(t *testing.T) {
		e := requireAdminEncryptor(t, adminConfig(&fakeVault{}))
		fake := &fakeClientStream{ctx: t.Context()}
		cs := openStream(t, e, fake)

		ack := &adminservice.StreamWorkflowReplicationMessagesRequest{
			Attributes: &adminservice.StreamWorkflowReplicationMessagesRequest_SyncReplicationState{
				SyncReplicationState: &replication.SyncReplicationState{InclusiveLowWatermark: 42},
			},
		}
		require.NoError(t, cs.SendMsg(ack))
		require.Len(t, fake.sent, 1)
		require.True(t, proto.Equal(ack, fake.sent[0]))
	})

	t.Run("no vault returns the stream untouched", func(t *testing.T) {
		e := requireAdminEncryptor(t, AdminEncryptorConfig{})
		fake := &fakeClientStream{ctx: t.Context()}
		require.Same(t, fake, openStream(t, e, fake))
	})
}

func openStream(t *testing.T, e *AdminEncryptor, fake *fakeClientStream) grpc.ClientStream {
	t.Helper()

	cs, err := e.Stream(t.Context(), &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, nil,
		"/temporal.server.api.adminservice.v1.AdminService/StreamWorkflowReplicationMessages",
		func(context.Context, *grpc.StreamDesc, *grpc.ClientConn, string, ...grpc.CallOption) (grpc.ClientStream, error) {
			return fake, nil
		})
	require.NoError(t, err)

	return cs
}

func streamMessages(tasks ...*replication.ReplicationTask) *adminservice.StreamWorkflowReplicationMessagesResponse {
	return &adminservice.StreamWorkflowReplicationMessagesResponse{
		Attributes: &adminservice.StreamWorkflowReplicationMessagesResponse_Messages{
			Messages: &replication.WorkflowReplicationMessages{ReplicationTasks: tasks},
		},
	}
}

// streamDetails returns the activity details of the first task in r.
func streamDetails(r *adminservice.StreamWorkflowReplicationMessagesResponse) *common.Payloads {
	return r.GetMessages().GetReplicationTasks()[0].GetSyncActivityTaskAttributes().GetDetails()
}

func TestAdminEncryptorAddTasks(t *testing.T) {
	// When state-based replication falls back to events, the receiving cluster
	// hands the source its task equivalents through AddTasks. Sealing must let
	// those replication tasks through, and keep refusing the HSM or CHASM data
	// other task categories can carry.
	replicationBlob, err := serializer.ReplicationTaskInfoToBlob(&persistence.ReplicationTaskInfo{
		NamespaceId: "ns-id",
		WorkflowId:  "wf-id",
		TaskId:      7,
	})
	require.NoError(t, err)

	addTasks := func(category int32, blob *common.DataBlob) *adminservice.AddTasksRequest {
		return &adminservice.AddTasksRequest{
			ShardId: 1,
			Tasks:   []*adminservice.AddTasksRequest_Task{{CategoryId: category, Blob: blob}},
		}
	}

	t.Run("replication tasks are sent as they are", func(t *testing.T) {
		obs := &recordingObserver{}
		cfg := adminConfig(&fakeVault{})
		cfg.Observer = obs
		e := requireAdminEncryptor(t, cfg)

		req := addTasks(int32(tasks.CategoryIDReplication), replicationBlob)
		want := proto.Clone(req)
		invoked := false

		err := adminCall(t, e.Unary, req, new(adminservice.AddTasksResponse), func() error {
			invoked = true
			return nil
		})
		require.NoError(t, err)
		require.True(t, invoked)
		require.True(t, proto.Equal(want, req))
		require.Empty(t, obs.rejected)
		require.Empty(t, obs.passed, "nothing opaque was sent, so nothing is reported")
	})

	t.Run("tasks of other categories are refused only for the CHASM data in them", func(t *testing.T) {
		withChasm, err := serializer.TransferTaskInfoToBlob(&persistence.TransferTaskInfo{
			TaskDetails: &persistence.TransferTaskInfo_ChasmTaskInfo{
				ChasmTaskInfo: &persistence.ChasmTaskInfo{Data: &common.DataBlob{Data: []byte("component")}},
			},
		})
		require.NoError(t, err)
		without, err := serializer.TransferTaskInfoToBlob(&persistence.TransferTaskInfo{WorkflowId: "wf-id"})
		require.NoError(t, err)

		obs := &recordingObserver{}
		cfg := adminConfig(&fakeVault{})
		cfg.Observer = obs
		e := requireAdminEncryptor(t, cfg)

		err = adminCall(t, e.Unary, addTasks(int32(tasks.CategoryIDTransfer), withChasm),
			new(adminservice.AddTasksResponse), func() error { return nil })
		requireGenericVisitError(t, err, "cannot seal opaque chasm data")
		require.Equal(t, []string{"chasm TransferTaskInfo/TaskDetails/ChasmTaskInfo/ChasmTaskInfo/Data"}, obs.rejected)

		err = adminCall(t, e.Unary, addTasks(int32(tasks.CategoryIDTransfer), without),
			new(adminservice.AddTasksResponse), func() error { return nil })
		require.NoError(t, err)
	})

	t.Run("a replication blob that is not a replication task is refused", func(t *testing.T) {
		e := requireAdminEncryptor(t, adminConfig(&fakeVault{}))
		garbage := &common.DataBlob{EncodingType: enums.ENCODING_TYPE_PROTO3, Data: []byte{0xff, 0xff, 0xff}}

		err := adminCall(t, e.Unary, addTasks(int32(tasks.CategoryIDReplication), garbage),
			new(adminservice.AddTasksResponse), func() error { return nil })
		requireGenericVisitError(t, err, "cannot seal opaque task data")
	})
}

func TestAdminEncryptorBindsToTheReplicationNamespace(t *testing.T) {
	// Admin traffic has no label func, so it is bound to the replication key's
	// name whatever namespace the context carries, and a strict vault still opens
	// it, since nothing is compared on open.
	ctx := context.WithValue(t.Context(), NamespaceKey, "some-namespace")
	reply := dlqReply(activityTask(payloads("a")))

	seal := requireAdminEncryptor(t, reverseConfig(realVault(t, crypto.BindingPermissive)))
	require.NoError(t, adminCallWith(ctx, seal.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error { return nil }))
	require.Equal(t, []string{config.ReplicationKeyNamespace}, boundTo(activityDetails(reply)))

	obs := &recordingBindingObserver{}
	cfg := adminConfig(realVault(t, crypto.BindingStrict))
	cfg.Binding = obs
	open := requireAdminEncryptor(t, cfg)

	require.NoError(t, adminCallWith(ctx, open.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error { return nil }))
	require.Equal(t, []string{"a"}, data(activityDetails(reply)))
	require.Empty(t, obs.unbound)
}

// fakeNamespaces resolves IDs from a map, or fails with err when it is set,
// counting the lookups it serves.
type fakeNamespaces struct {
	mu    sync.Mutex
	names map[string]string
	err   error
	calls int
}

func (f *fakeNamespaces) LocalName(_ context.Context, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return "", f.err
	}

	name, ok := f.names[id]
	if !ok {
		return "", errors.New("no namespace with ID " + id)
	}

	return name, nil
}

// activityTaskIn is activityTask for the namespace with ID id.
func activityTaskIn(id string, details *common.Payloads) *replication.ReplicationTask {
	task := activityTask(details)
	task.GetSyncActivityTaskAttributes().NamespaceId = id
	return task
}

// namespacedConfig is cfg resolving IDs through names and labeling with
// peerLabel.
func namespacedConfig(cfg AdminEncryptorConfig, names NamespaceResolver) AdminEncryptorConfig {
	cfg.Label = peerLabel
	cfg.Namespaces = names
	return cfg
}

func TestAdminEncryptorBindsEachTaskToItsNamespace(t *testing.T) {
	names := &fakeNamespaces{names: map[string]string{"id-a": "a", "id-b": "b"}}
	e := requireAdminEncryptor(t, namespacedConfig(reverseConfig(realVault(t, crypto.BindingPermissive)), names))

	reply := dlqReply(activityTaskIn("id-a", payloads("1")), activityTaskIn("id-b", payloads("2")))
	require.NoError(t, adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error { return nil }))

	got := reply.GetReplicationTasks()
	require.Equal(t, []string{"peer-a"}, boundTo(got[0].GetSyncActivityTaskAttributes().GetDetails()))
	require.Equal(t, []string{"peer-b"}, boundTo(got[1].GetSyncActivityTaskAttributes().GetDetails()))
}

func TestAdminEncryptorChecksEachTaskOnOpen(t *testing.T) {
	names := &fakeNamespaces{names: map[string]string{"id-a": "a"}}
	sealer := realVault(t, crypto.BindingPermissive)

	open := func(t *testing.T, mode crypto.BindingMode, held *common.Payloads) (*adminservice.GetDLQReplicationMessagesResponse, *recordingBindingObserver, error) {
		obs := &recordingBindingObserver{}
		cfg := namespacedConfig(adminConfig(realVault(t, mode)), names)
		cfg.Binding = obs
		e := requireAdminEncryptor(t, cfg)

		reply := new(adminservice.GetDLQReplicationMessagesResponse)
		err := adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error {
			reply.ReplicationTasks = []*replication.ReplicationTask{activityTaskIn("id-a", held)}
			return nil
		})

		return reply, obs, err
	}

	t.Run("strict opens a payload bound to the task's label", func(t *testing.T) {
		reply, obs, err := open(t, crypto.BindingStrict, sealedFor(t, sealer, "peer-a", "mine"))
		require.NoError(t, err)
		require.Equal(t, []string{"mine"}, data(activityDetails(reply)))
		require.Empty(t, obs.mismatched)
	})

	t.Run("strict refuses one bound to the replication key and counts it under the local name", func(t *testing.T) {
		_, obs, err := open(t, crypto.BindingStrict, sealedFor(t, sealer, config.ReplicationKeyNamespace, "old"))
		require.ErrorIs(t, err, crypto.ErrNamespaceMismatch)
		require.Equal(t, []string{"a"}, obs.mismatched)
	})
}

// recordingNamespaceObserver remembers the IDs it is told failed to resolve.
type recordingNamespaceObserver struct {
	mu  sync.Mutex
	ids []string
}

func (o *recordingNamespaceObserver) UnresolvedNamespace(id string, _ error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ids = append(o.ids, id)
}

func TestAdminEncryptorUnresolvedNamespace(t *testing.T) {
	down := errors.New("frontend unavailable")

	t.Run("falls back to the replication key and reports it", func(t *testing.T) {
		obs := &recordingNamespaceObserver{}
		cfg := namespacedConfig(reverseConfig(realVault(t, crypto.BindingPermissive)), &fakeNamespaces{err: down})
		cfg.NamespaceObserver = obs
		e := requireAdminEncryptor(t, cfg)

		reply := dlqReply(activityTaskIn("id-a", payloads("1")))
		require.NoError(t, adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error { return nil }))
		require.Equal(t, []string{config.ReplicationKeyNamespace}, boundTo(activityDetails(reply)))
		require.Equal(t, []string{"id-a"}, obs.ids)
	})

	t.Run("strict fails the call and reports it", func(t *testing.T) {
		obs := &recordingNamespaceObserver{}
		cfg := namespacedConfig(reverseConfig(realVault(t, crypto.BindingStrict)), &fakeNamespaces{err: down})
		cfg.StrictNamespaces = true
		cfg.NamespaceObserver = obs
		e := requireAdminEncryptor(t, cfg)

		reply := dlqReply(activityTaskIn("id-a", payloads("1")))
		err := adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error { return nil })
		require.ErrorContains(t, err, "frontend unavailable")
		require.ErrorContains(t, err, "id-a")
		require.Equal(t, []string{"1"}, data(activityDetails(reply)), "nothing is sealed")
		require.Equal(t, []string{"id-a"}, obs.ids)
	})
}

// inputInBlob returns the input of the single event eventBlob wrote.
func inputInBlob(t *testing.T, blob *common.DataBlob) *common.Payloads {
	t.Helper()

	events, err := serializer.DeserializeEvents(blob)
	require.NoError(t, err)
	require.Len(t, events, 1)

	return events[0].GetWorkflowExecutionStartedEventAttributes().GetInput()
}

// A response whose payloads name no namespace is bound to the one its request
// names by ID.
func TestAdminEncryptorBindsRepliesToTheRequestNamespaceID(t *testing.T) {
	names := &fakeNamespaces{names: map[string]string{"id-a": "a"}}
	e := requireAdminEncryptor(t, namespacedConfig(reverseConfig(realVault(t, crypto.BindingPermissive)), names))

	req := &adminservice.GetWorkflowExecutionRawHistoryV2Request{NamespaceId: "id-a"}
	reply := &adminservice.GetWorkflowExecutionRawHistoryV2Response{
		HistoryBatches: []*common.DataBlob{eventBlob(t, payloads("1"))},
	}
	require.NoError(t, adminCall(t, e.Unary, req, reply, func() error { return nil }))
	require.Equal(t, []string{"peer-a"}, boundTo(inputInBlob(t, reply.GetHistoryBatches()[0])))
}

func TestAdminEncryptorSystemNamespaceUnary(t *testing.T) {
	v := &fakeVault{sealErr: errors.New("namespace key mapping was not found")}
	runs := &fakeRuns{}
	cfg := reverseConfig(v)
	cfg.Runs = runs
	cfg.EncodeFailures = true
	inbound := requireAdminEncryptor(t, cfg)
	cfg.Reverse = false
	outbound := requireAdminEncryptor(t, cfg)

	req := &adminservice.GetWorkflowExecutionRawHistoryV2Request{
		NamespaceId: primitives.SystemNamespaceID,
		Execution:   &common.WorkflowExecution{WorkflowId: "migration", RunId: "run"},
	}
	input := payloads("system history")
	reply := &adminservice.GetWorkflowExecutionRawHistoryV2Response{
		HistoryBatches: []*common.DataBlob{eventBlob(t, input)},
	}
	require.NoError(t, adminCall(t, inbound.Unary, req, reply, func() error { return nil }))
	require.True(t, proto.Equal(input, inputInBlob(t, reply.GetHistoryBatches()[0])))

	st, err := status.New(codes.FailedPrecondition, "query failed").
		WithDetails(&errordetails.QueryFailedFailure{Failure: appFailure("query failed", "stack")})
	require.NoError(t, err)
	err = adminCall(t, inbound.Unary, req, new(adminservice.GetWorkflowExecutionRawHistoryV2Response), st.Err)
	require.True(t, proto.Equal(st.Proto(), status.Convert(err).Proto()))

	// A partial state mutation can omit its namespace ID even when its
	// request was addressed by ID.
	activity := &persistence.ActivityInfo{LastHeartbeatDetails: payloads("heartbeat")}
	wantActivity := proto.Clone(activity)
	state := &adminservice.SyncWorkflowStateResponse{
		VersionedTransitionArtifact: &replication.VersionedTransitionArtifact{
			StateAttributes: &replication.VersionedTransitionArtifact_SyncWorkflowStateMutationAttributes{
				SyncWorkflowStateMutationAttributes: &replication.SyncWorkflowStateMutationAttributes{
					StateMutation: &persistence.WorkflowMutableStateMutation{
						UpdatedActivityInfos: map[int64]*persistence.ActivityInfo{1: activity},
					},
				},
			},
		},
	}
	syncReq := &adminservice.SyncWorkflowStateRequest{NamespaceId: primitives.SystemNamespaceID, Execution: req.Execution}
	require.NoError(t, adminCall(t, inbound.Unary, syncReq, state, func() error { return nil }))
	require.True(t, proto.Equal(wantActivity, activity))
	require.Empty(t, runs.calls)

	ctx := context.WithValue(t.Context(), NamespaceKey, primitives.SystemLocalNamespace)
	named := &adminservice.ImportWorkflowExecutionRequest{
		Namespace:      primitives.SystemLocalNamespace,
		HistoryBatches: []*common.DataBlob{eventBlob(t, input)},
	}
	require.NoError(t, adminCallWith(ctx, outbound.Unary, named, new(adminservice.ImportWorkflowExecutionResponse), func() error {
		require.True(t, proto.Equal(input, inputInBlob(t, named.GetHistoryBatches()[0])))
		return nil
	}))
	require.Empty(t, v.namespaces())
}

func TestAdminEncryptorSystemNamespaceInMixedStream(t *testing.T) {
	v := &fakeVault{}
	runs := &fakeRuns{system: map[string]bool{"user-run": false}}
	cfg := reverseConfig(v)
	cfg.Runs = runs
	cfg.EncodeFailures = true
	e := requireAdminEncryptor(t, cfg)

	systemFailure := appFailure("system failure", "system stack")
	systemFailure.GetApplicationFailureInfo().Details = payloads("system detail")
	system := failedHistoryTask(t, "system-run", systemFailure)
	system.GetHistoryTaskAttributes().NamespaceId = primitives.SystemNamespaceID
	user := historyTask(t, "user-run", payloads("user input"))
	cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(system, user)}})

	reply := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, cs.RecvMsg(reply))
	tasks := reply.GetMessages().GetReplicationTasks()
	require.Len(t, tasks, 2)
	gotFailure := eventsOf(t, tasks[0])[0].GetActivityTaskFailedEventAttributes().GetFailure()
	require.True(t, proto.Equal(systemFailure, gotFailure))
	require.Equal(t, 1, sealedCount(inputInBlob(t, tasks[1].GetHistoryTaskAttributes().GetEvents())))
	require.Equal(t, []string{config.ReplicationKeyNamespace}, v.namespaces())
	require.Equal(t, []string{"user-run"}, runs.runIDs())
}

// A reply that names no run, such as raw history, is scoped to the run its
// request names, so a visitor can tell which run its payloads belong to.
func TestAdminUnaryScopesRunFromRequest(t *testing.T) {
	exec := &common.WorkflowExecution{WorkflowId: "wf", RunId: "run"}
	want := RunRef{NamespaceID: "ns-id", WorkflowID: "wf", RunID: "run"}

	tests := []struct {
		name  string
		req   proto.Message
		reply proto.Message
	}{
		{
			name: "raw history",
			req:  &adminservice.GetWorkflowExecutionRawHistoryV2Request{NamespaceId: "ns-id", Execution: exec},
			reply: &adminservice.GetWorkflowExecutionRawHistoryV2Response{
				HistoryBatches: []*common.DataBlob{eventBlob(t, payloads("1"))},
			},
		},
		{
			name: "sync workflow state",
			req:  &adminservice.SyncWorkflowStateRequest{NamespaceId: "ns-id", Execution: exec},
			reply: &adminservice.SyncWorkflowStateResponse{
				VersionedTransitionArtifact: &replication.VersionedTransitionArtifact{
					StateAttributes: &replication.VersionedTransitionArtifact_SyncWorkflowStateSnapshotAttributes{
						SyncWorkflowStateSnapshotAttributes: &replication.SyncWorkflowStateSnapshotAttributes{
							State: &persistence.WorkflowMutableState{
								ActivityInfos: map[int64]*persistence.ActivityInfo{1: {
									LastHeartbeatDetails: payloads("1"),
								}},
							},
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var seen []RunRef
			resp := &adminVisit{
				payloads: &proxy.VisitPayloadsOptions{
					Visitor: func(vctx *proxy.VisitPayloadsContext, in []*common.Payload) ([]*common.Payload, error) {
						r, ok := runFrom(vctx)
						require.True(t, ok, "payloads visited without a run")
						seen = append(seen, r)
						return in, nil
					},
				},
				opaque: func(string, []byte) error { return nil },
			}

			unary := adminUnary(nil, resp, nil)
			require.NoError(t, adminCall(t, unary, tt.req, tt.reply, func() error { return nil }))
			require.Equal(t, []RunRef{want}, seen)
		})
	}
}

// A request that names a run only in part scopes nothing to a run: a run
// needs its namespace ID as well as its IDs. ImportWorkflowExecution names
// its execution but its namespace only by name.
func TestAdminUnaryLeavesPartialRunsUnscoped(t *testing.T) {
	exec := &common.WorkflowExecution{WorkflowId: "wf", RunId: "run"}
	history := func() []*common.DataBlob { return []*common.DataBlob{eventBlob(t, payloads("1"))} }

	tests := []struct {
		name string
		req  proto.Message
	}{
		{
			name: "namespace ID but no execution",
			req:  &adminservice.GetWorkflowExecutionRawHistoryV2Request{NamespaceId: "ns-id"},
		},
		{
			name: "execution but no namespace ID",
			req:  &adminservice.ImportWorkflowExecutionRequest{Namespace: "ns", Execution: exec, HistoryBatches: history()},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			visited := 0
			visit := &adminVisit{
				payloads: &proxy.VisitPayloadsOptions{
					Visitor: func(vctx *proxy.VisitPayloadsContext, in []*common.Payload) ([]*common.Payload, error) {
						visited++
						r, ok := runFrom(vctx)
						require.False(t, ok, "payloads visited with run %+v", r)
						return in, nil
					},
				},
				opaque: func(string, []byte) error { return nil },
			}
			reply := &adminservice.GetWorkflowExecutionRawHistoryV2Response{HistoryBatches: history()}

			unary := adminUnary(visit, visit, nil)
			require.NoError(t, adminCall(t, unary, tt.req, reply, func() error { return nil }))
			require.NotZero(t, visited)
		})
	}
}

// A request naming its namespace by name has had the local name stamped on the
// context by the server, so it is bound by that with no lookup.
func TestAdminEncryptorBindsToTheStampedNamespace(t *testing.T) {
	names := &fakeNamespaces{}
	e := requireAdminEncryptor(t, namespacedConfig(adminConfig(realVault(t, crypto.BindingPermissive)), names))

	ctx := context.WithValue(t.Context(), NamespaceKey, "a")
	req := &adminservice.ImportWorkflowExecutionRequest{
		Namespace:      "a",
		HistoryBatches: []*common.DataBlob{eventBlob(t, payloads("1"))},
	}
	require.NoError(t, adminCallWith(ctx, e.Unary, req, new(adminservice.ImportWorkflowExecutionResponse), func() error { return nil }))
	require.Equal(t, []string{"peer-a"}, boundTo(inputInBlob(t, req.GetHistoryBatches()[0])))
	require.Zero(t, names.calls, "no lookup")
}

// A stream proxy passes on what the encryptor failed, and only that, so a
// failed visit is marked, with a status that keeps the detail out of what
// reaches the peer.
func TestAdminEncryptorStreamVisitErrors(t *testing.T) {
	t.Run("a failed visit is a VisitError with a generic status", func(t *testing.T) {
		e := requireAdminEncryptor(t, reverseConfig(&fakeVault{}))
		cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF,
			recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(hsmTask("x"))}})

		err := cs.RecvMsg(new(adminservice.StreamWorkflowReplicationMessagesResponse))

		var visitErr *VisitError
		require.ErrorAs(t, err, &visitErr)
		require.ErrorContains(t, err, "StateMachineNode", "the detail stays in the error for logging")

		st := status.Convert(err)
		require.Equal(t, codes.Internal, st.Code(), "not the cause's FailedPrecondition")
		require.NotContains(t, st.Message(), "StateMachineNode", "the status carries no detail")
		require.Contains(t, st.Message(), "see its logs")
	})

	t.Run("an unresolved namespace is Internal and not named", func(t *testing.T) {
		cfg := namespacedConfig(reverseConfig(realVault(t, crypto.BindingStrict)), &fakeNamespaces{err: errors.New("frontend unavailable")})
		cfg.StrictNamespaces = true
		e := requireAdminEncryptor(t, cfg)
		cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF,
			recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(activityTaskIn("id-a", payloads("1")))}})

		err := cs.RecvMsg(new(adminservice.StreamWorkflowReplicationMessagesResponse))
		require.ErrorContains(t, err, "id-a")

		st := status.Convert(err)
		require.Equal(t, codes.Internal, st.Code())
		require.NotContains(t, st.Message(), "id-a")
	})

	t.Run("a stream error whose details fail to open", func(t *testing.T) {
		e := requireAdminEncryptor(t, adminConfig(&fakeVault{openErr: errors.New("kms down")}))
		st, err := status.New(codes.FailedPrecondition, "nope").WithDetails(&errordetails.QueryFailedFailure{
			Failure: &failure.Failure{FailureInfo: &failure.Failure_ApplicationFailureInfo{
				ApplicationFailureInfo: &failure.ApplicationFailureInfo{Details: sealed(t, "detail")},
			}},
		})
		require.NoError(t, err)
		cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: st.Err()})

		requireGenericVisitError(t, cs.RecvMsg(new(adminservice.StreamWorkflowReplicationMessagesResponse)), "kms down")
	})

	t.Run("errors from the stream itself are left as they are and not reported", func(t *testing.T) {
		obs := &recordingVisitErrorObserver{}
		cfg := adminConfig(&fakeVault{})
		cfg.VisitErrors = obs
		e := requireAdminEncryptor(t, cfg)
		upstream := status.Error(codes.Unavailable, "remote went away")
		cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: upstream})

		err := cs.RecvMsg(new(adminservice.StreamWorkflowReplicationMessagesResponse))

		var visitErr *VisitError
		require.NotErrorAs(t, err, &visitErr)
		require.Equal(t, "remote went away", status.Convert(err).Message())
		require.Empty(t, obs.streams)
	})

	t.Run("a failed visit is reported as a stream, not a unary call", func(t *testing.T) {
		obs := &recordingVisitErrorObserver{}
		cfg := reverseConfig(&fakeVault{})
		cfg.VisitErrors = obs
		e := requireAdminEncryptor(t, cfg)
		cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF,
			recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(hsmTask("x"))}})

		require.Error(t, cs.RecvMsg(new(adminservice.StreamWorkflowReplicationMessagesResponse)))
		require.Empty(t, obs.failed)
		require.Len(t, obs.streams, 1)
		require.Contains(t, obs.streams[0], "/StreamWorkflowReplicationMessages: ")
		require.Contains(t, obs.streams[0], "StateMachineNode")
	})
}

// recordingVisitErrorObserver remembers every failed visit it is told about,
// as "method: error", unary calls and streams apart.
type recordingVisitErrorObserver struct {
	mu      sync.Mutex
	failed  []string
	streams []string
}

func (o *recordingVisitErrorObserver) VisitFailed(method string, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.failed = append(o.failed, method+": "+err.Error())
}

func (o *recordingVisitErrorObserver) StreamVisitFailed(method string, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.streams = append(o.streams, method+": "+err.Error())
}

// requireGenericVisitError checks err is a VisitError as gRPC will see it:
// outermost, Internal, and saying nothing about the cause.
func requireGenericVisitError(t *testing.T, err error, cause string) {
	t.Helper()

	visitErr, ok := err.(*VisitError) //nolint:errorlint // outermost is the point: gRPC rewrites the message of a wrapped status
	require.True(t, ok, "want a *VisitError outermost, got %T: %v", err, err)
	require.ErrorContains(t, visitErr, cause, "the cause stays in the error")

	st := status.Convert(err)
	require.Equal(t, codes.Internal, st.Code())
	require.NotContains(t, st.Message(), cause)
}

const testAdminMethod = "/temporal.server.api.adminservice.v1.AdminService/Test"

func TestAdminEncryptorUnaryVisitErrors(t *testing.T) {
	t.Run("a request that fails to seal", func(t *testing.T) {
		obs := &recordingVisitErrorObserver{}
		cfg := AdminEncryptorConfig{EncryptorConfig: EncryptorConfig{Enabled: true, Vault: &fakeVault{sealErr: errors.New("kms down")}}}
		cfg.VisitErrors = obs
		e := requireAdminEncryptor(t, cfg)

		req := &adminservice.ImportWorkflowExecutionRequest{HistoryBatches: []*common.DataBlob{eventBlob(t, payloads("x"))}}
		err := adminCall(t, e.Unary, req, new(adminservice.ImportWorkflowExecutionResponse), func() error { return nil })

		requireGenericVisitError(t, err, "kms down")
		require.Len(t, obs.failed, 1)
		require.Contains(t, obs.failed[0], testAdminMethod+": ")
		require.Contains(t, obs.failed[0], "kms down")
	})

	t.Run("a reply that fails to open", func(t *testing.T) {
		obs := &recordingVisitErrorObserver{}
		cfg := adminConfig(&fakeVault{openErr: errors.New("kms down")})
		cfg.VisitErrors = obs
		e := requireAdminEncryptor(t, cfg)

		reply := new(adminservice.GetDLQReplicationMessagesResponse)
		err := adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, reply, func() error {
			reply.ReplicationTasks = []*replication.ReplicationTask{activityTask(sealed(t, "x"))}
			return nil
		})

		requireGenericVisitError(t, err, "kms down")
		require.Len(t, obs.failed, 1)
	})

	t.Run("error details that fail to open", func(t *testing.T) {
		obs := &recordingVisitErrorObserver{}
		cfg := adminConfig(&fakeVault{openErr: errors.New("kms down")})
		cfg.VisitErrors = obs
		e := requireAdminEncryptor(t, cfg)

		st, err := status.New(codes.FailedPrecondition, "nope").WithDetails(&errordetails.QueryFailedFailure{
			Failure: &failure.Failure{FailureInfo: &failure.Failure_ApplicationFailureInfo{
				ApplicationFailureInfo: &failure.ApplicationFailureInfo{Details: sealed(t, "detail")},
			}},
		})
		require.NoError(t, err)

		got := adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, new(adminservice.ReapplyEventsResponse), st.Err)

		requireGenericVisitError(t, got, "kms down")
		require.Len(t, obs.failed, 1)
	})

	t.Run("errors from the call itself are left as they are and not reported", func(t *testing.T) {
		obs := &recordingVisitErrorObserver{}
		cfg := adminConfig(&fakeVault{})
		cfg.VisitErrors = obs
		e := requireAdminEncryptor(t, cfg)

		upstream := status.Error(codes.Unavailable, "remote went away")
		got := adminCall(t, e.Unary, &adminservice.ReapplyEventsRequest{}, new(adminservice.ReapplyEventsResponse), func() error {
			return upstream
		})

		require.Equal(t, codes.Unavailable, status.Code(got))
		require.Equal(t, "remote went away", status.Convert(got).Message())
		require.Empty(t, obs.failed)
	})
}

// Nothing wraps a visit failure today, but if something did, gRPC would take
// the wrapper's text for the status, cause and all.
func TestSurfaceUnwrapsAVisitError(t *testing.T) {
	cause := &VisitError{err: errors.New("kms down for key arn:secret")}
	wrapped := fmt.Errorf("visiting: %w", cause)
	require.Contains(t, status.Convert(wrapped).Message(), "arn:secret", "control: gRPC uses the wrapper's text")

	requireGenericVisitError(t, surface(wrapped), "arn:secret")

	plain := errors.New("not ours")
	require.Same(t, plain, surface(plain))
}

// fakeRuns classifies runs by run ID: those in system are system runs, those in
// errs fail, and every call is recorded.
type fakeRuns struct {
	mu     sync.Mutex
	system map[string]bool
	errs   map[string]error
	calls  []RunRef
	// sealing is each call's direction.
	sealing []bool
}

func (f *fakeRuns) SystemRun(_ context.Context, r RunRef, sealing bool) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r)
	f.sealing = append(f.sealing, sealing)

	if err := f.errs[r.RunID]; err != nil {
		return false, err
	}

	return f.system[r.RunID], nil
}

func (f *fakeRuns) runIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	ids := make([]string, len(f.calls))
	for i, r := range f.calls {
		ids[i] = r.RunID
	}

	return ids
}

// recordingRunObserver remembers what it was told, as "ns" for passed and
// not found, "ns: err" for failed, and "ns/reason" for
// skipped.
type recordingRunObserver struct {
	mu                                        sync.Mutex
	passed, notFound, failed, skipped, sealed []string
}

func (o *recordingRunObserver) SystemSealed(ns, reason string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sealed = append(o.sealed, ns+"/"+reason)
}

func (o *recordingRunObserver) NestedOpenSkipped(ns, reason string, _ error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.skipped = append(o.skipped, ns+"/"+reason)
}

func (o *recordingRunObserver) SystemPassed(ns string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.passed = append(o.passed, ns)
}

func (o *recordingRunObserver) RunNotFound(ns string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.notFound = append(o.notFound, ns)
}

func (o *recordingRunObserver) ClassifyFailed(ns string, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.failed = append(o.failed, ns+": "+err.Error())
}

// historyTask is a history replication task for run in namespace id-a whose
// events are one workflow started event with input in.
func historyTask(t *testing.T, run string, in *common.Payloads) *replication.ReplicationTask {
	t.Helper()

	return &replication.ReplicationTask{
		Attributes: &replication.ReplicationTask_HistoryTaskAttributes{
			HistoryTaskAttributes: &replication.HistoryTaskAttributes{
				NamespaceId: "id-a",
				WorkflowId:  "wf-" + run,
				RunId:       run,
				Events:      eventBlob(t, in),
			},
		},
	}
}

// scheduleInput is the input of a scheduler run: StartScheduleArgs encoded as
// binary/protobuf, whose action carries one customer payload.
func scheduleInput(t *testing.T) *common.Payloads {
	t.Helper()

	p, err := converter.NewProtoPayloadConverter().ToPayload(scheduleArgs())
	require.NoError(t, err)

	return &common.Payloads{Payloads: []*common.Payload{p}}
}

// scheduleArgsIn decodes the StartScheduleArgs scheduleInput wrote, requiring
// the outer payload to be readable.
func scheduleArgsIn(t *testing.T, ps *common.Payloads) *schedulespb.StartScheduleArgs {
	t.Helper()

	require.Len(t, ps.GetPayloads(), 1)
	require.False(t, isSealed(ps.GetPayloads()[0]), "the system run's outer payload is readable")

	args := &schedulespb.StartScheduleArgs{}
	require.NoError(t, converter.NewProtoPayloadConverter().FromPayload(ps.GetPayloads()[0], args))

	return args
}

func TestAdminEncryptorSealsSystemRunNestedOnly(t *testing.T) {
	runs := &fakeRuns{system: map[string]bool{"run-a": true}}
	obs := &recordingRunObserver{}
	cfg := reverseConfig(realVault(t, crypto.BindingPermissive))
	cfg.Runs = runs
	cfg.RunObserver = obs
	e := requireAdminEncryptor(t, cfg)

	cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(
			historyTask(t, "run-a", scheduleInput(t)),
			historyTask(t, "run-b", payloads("customer")),
		)}})

	got := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, cs.RecvMsg(got))
	tasks := got.GetMessages().GetReplicationTasks()

	args := scheduleArgsIn(t, inputInBlob(t, tasks[0].GetHistoryTaskAttributes().GetEvents()))
	nested := args.GetSchedule().GetAction().GetStartWorkflow().GetInput().GetPayloads()
	require.Len(t, nested, 1)
	require.True(t, isSealed(nested[0]), "the customer payload inside is sealed")

	b := inputInBlob(t, tasks[1].GetHistoryTaskAttributes().GetEvents())
	require.Equal(t, 1, sealedCount(b))
	require.NotContains(t, data(b), "customer")

	require.ElementsMatch(t, []string{"run-a", "run-b"}, runs.runIDs())
	require.Equal(t, []string{"id-a"}, obs.passed)
	require.Empty(t, obs.failed)
}

// Each direction tells the classifier which it is, so an answer taken from
// the peer's data on the open side never decides what is sealed.
func TestAdminEncryptorTellsRunsTheDirection(t *testing.T) {
	v := realVault(t, crypto.BindingPermissive)
	for _, reverse := range []bool{false, true} {
		runs := &fakeRuns{}
		cfg := adminConfig(v)
		cfg.Reverse = reverse
		cfg.Runs = runs
		e := requireAdminEncryptor(t, cfg)

		cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF,
			recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(historyTask(t, "run-a", payloads("x")))}})
		require.NoError(t, cs.RecvMsg(new(adminservice.StreamWorkflowReplicationMessagesResponse)))

		// A reversed encryptor seals what it receives; the other opens it.
		require.Equal(t, []bool{reverse}, runs.sealing, "reverse=%t", reverse)
	}
}

func TestAdminEncryptorClassifyErrorFailsMessage(t *testing.T) {
	down := errors.New("frontend unavailable")
	runs := &fakeRuns{errs: map[string]error{"run-a": down}}
	obs := &recordingRunObserver{}
	cfg := reverseConfig(realVault(t, crypto.BindingPermissive))
	cfg.Runs = runs
	cfg.RunObserver = obs
	e := requireAdminEncryptor(t, cfg)

	cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(
			historyTask(t, "run-a", scheduleInput(t)),
		)}})

	err := cs.RecvMsg(new(adminservice.StreamWorkflowReplicationMessagesResponse))
	var visitErr *VisitError
	require.ErrorAs(t, err, &visitErr)
	require.ErrorIs(t, err, down)
	require.Equal(t, codes.Internal, status.Code(err))
	require.Equal(t, []string{"id-a: frontend unavailable"}, obs.failed)
	require.Empty(t, obs.passed)
}

// A system run's payload sealed whole, as it was before system runs were told
// apart, still opens, and so do the payloads nested inside it.
func TestAdminEncryptorOpensLegacySealedSystemPayload(t *testing.T) {
	v := realVault(t, crypto.BindingPermissive)
	legacy := requireAdminEncryptor(t, reverseConfig(v))
	cs := openStream(t, legacy, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(
			historyTask(t, "run-a", scheduleInput(t)),
		)}})
	onWire := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, cs.RecvMsg(onWire))
	require.Equal(t, 1, sealedCount(inputInBlob(t, onWire.GetMessages().GetReplicationTasks()[0].GetHistoryTaskAttributes().GetEvents())))

	cfg := adminConfig(v)
	cfg.Runs = &fakeRuns{system: map[string]bool{"run-a": true}}
	opener := requireAdminEncryptor(t, cfg)
	cs = openStream(t, opener, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{onWire}})
	got := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, cs.RecvMsg(got))

	args := scheduleArgsIn(t, inputInBlob(t, got.GetMessages().GetReplicationTasks()[0].GetHistoryTaskAttributes().GetEvents()))
	require.True(t, proto.Equal(scheduleArgs(), args), "got %v", args)
}

// A new run from continue-as-new names no run of its own, so it is classified
// as its parent and its payloads cross like the parent's.
func TestAdminEncryptorContinueAsNewFollowsParent(t *testing.T) {
	runs := &fakeRuns{system: map[string]bool{"run-a": true}}
	cfg := reverseConfig(realVault(t, crypto.BindingPermissive))
	cfg.Runs = runs
	e := requireAdminEncryptor(t, cfg)

	task := historyTask(t, "run-a", scheduleInput(t))
	task.GetHistoryTaskAttributes().NewRunEvents = eventBlob(t, scheduleInput(t))
	cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(task)}})

	got := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, cs.RecvMsg(got))

	args := scheduleArgsIn(t, inputInBlob(t, got.GetMessages().GetReplicationTasks()[0].GetHistoryTaskAttributes().GetNewRunEvents()))
	nested := args.GetSchedule().GetAction().GetStartWorkflow().GetInput().GetPayloads()
	require.Len(t, nested, 1)
	require.True(t, isSealed(nested[0]), "the customer payload inside the new run is sealed")

	require.NotEmpty(t, runs.runIDs())
	for _, id := range runs.runIDs() {
		require.Equal(t, "run-a", id)
	}
}

// undecodableSystemInput is the input of a system run whose one payload claims
// a message type this proxy does not know, as a newer server could send.
func undecodableSystemInput() *common.Payloads {
	return &common.Payloads{Payloads: []*common.Payload{{
		Metadata: map[string][]byte{"encoding": []byte("binary/protobuf"), "messageType": []byte("temporal.server.api.future.v1.Args")},
		Data:     []byte("whatever"),
	}}}
}

// Opening has nothing to keep secret, so a system run's payload this proxy
// cannot see into reaches the local cluster as it came, counted, rather than
// failing the message.
func TestAdminEncryptorOpenPassesUndecodableSystemPayload(t *testing.T) {
	obs := &recordingRunObserver{}
	cfg := adminConfig(realVault(t, crypto.BindingPermissive))
	cfg.Runs = &fakeRuns{system: map[string]bool{"run-a": true}}
	cfg.RunObserver = obs
	e := requireAdminEncryptor(t, cfg)

	cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(
			historyTask(t, "run-a", undecodableSystemInput()),
		)}})

	got := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, cs.RecvMsg(got))
	in := inputInBlob(t, got.GetMessages().GetReplicationTasks()[0].GetHistoryTaskAttributes().GetEvents())
	require.True(t, proto.Equal(undecodableSystemInput(), in), "got %v", in)
	require.Equal(t, []string{"id-a/unknown_message_type"}, obs.skipped)
	require.Empty(t, obs.failed)
}

// Sealing the same payload seals it whole: its type is not on the readable
// list, so whatever it holds crosses sealed.
func TestAdminEncryptorSealsUndecodableSystemPayload(t *testing.T) {
	obs := &recordingRunObserver{}
	cfg := reverseConfig(realVault(t, crypto.BindingPermissive))
	cfg.Runs = &fakeRuns{system: map[string]bool{"run-a": true}}
	cfg.RunObserver = obs
	e := requireAdminEncryptor(t, cfg)

	cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(
			historyTask(t, "run-a", undecodableSystemInput()),
		)}})

	got := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, cs.RecvMsg(got))
	in := inputInBlob(t, got.GetMessages().GetReplicationTasks()[0].GetHistoryTaskAttributes().GetEvents())
	require.Equal(t, 1, sealedCount(in))
	require.Empty(t, obs.skipped)
}

// A unary call whose request names a system run scopes its reply to that run,
// error details included: a detail's payload crosses readable like the run's
// other payloads, while the same detail for a customer run is sealed.
func TestAdminEncryptorUnarySystemRunErrorDetails(t *testing.T) {
	for run, system := range map[string]bool{"run-a": true, "run-b": false} {
		t.Run(run, func(t *testing.T) {
			runs := &fakeRuns{system: map[string]bool{"run-a": true}}
			obs := &recordingRunObserver{}
			cfg := reverseConfig(realVault(t, crypto.BindingPermissive))
			cfg.Runs = runs
			cfg.RunObserver = obs
			e := requireAdminEncryptor(t, cfg)

			// A type on the readable list, so a system run's stays readable.
			listed, err := converter.NewProtoPayloadConverter().ToPayload(&schedulespb.CancelWorkflowRequest{Reason: "detail"})
			require.NoError(t, err)
			st, err := status.New(codes.FailedPrecondition, "nope").WithDetails(&errordetails.QueryFailedFailure{
				Failure: &failure.Failure{FailureInfo: &failure.Failure_ApplicationFailureInfo{
					ApplicationFailureInfo: &failure.ApplicationFailureInfo{Details: &common.Payloads{Payloads: []*common.Payload{listed}}},
				}},
			})
			require.NoError(t, err)

			req := &adminservice.GetWorkflowExecutionRawHistoryV2Request{
				NamespaceId: "id-a",
				Execution:   &common.WorkflowExecution{WorkflowId: "wf-" + run, RunId: run},
			}
			got := adminCall(t, e.Unary, req, new(adminservice.GetWorkflowExecutionRawHistoryV2Response), st.Err)
			require.Equal(t, codes.FailedPrecondition, status.Code(got))

			details := status.Convert(got).Details()
			require.Len(t, details, 1)
			qf, ok := details[0].(*errordetails.QueryFailedFailure)
			require.True(t, ok)
			detail := qf.GetFailure().GetApplicationFailureInfo().GetDetails()

			require.Equal(t, []RunRef{{NamespaceID: "id-a", WorkflowID: "wf-" + run, RunID: run}}, runs.calls)
			if system {
				require.Len(t, detail.GetPayloads(), 1)
				require.True(t, proto.Equal(listed, detail.GetPayloads()[0]), "got %v", detail)
				require.Equal(t, []string{"id-a"}, obs.passed)
			} else {
				require.Equal(t, 1, sealedCount(detail))
				require.Empty(t, obs.passed)
			}
		})
	}
}

// systemMemo is a system run's memo: the scheduler's own ScheduleInfo, which
// Cloud's server reads, beside a key the customer gave the schedule.
func systemMemo() map[string]*common.Payload {
	return map[string]*common.Payload{
		"ScheduleInfo": payloads("schedule-info").GetPayloads()[0],
		"customer":     payloads("customer-memo").GetPayloads()[0],
	}
}

// scheduleID is the workflow ID of run as a scheduler run.
func scheduleID(run string) string { return "temporal-sys-scheduler:" + run }

// memoTask is a history task for run, a scheduler run, whose events are a
// started event and a memo upsert, both carrying systemMemo.
func memoTask(t *testing.T, run string) *replication.ReplicationTask {
	t.Helper()

	return memoTaskOf(t, scheduleID(run), run, systemMemo)
}

// memoTaskOf is a history task for run of workflow wf whose events are a
// started event and a memo upsert, each carrying a memo from memo.
func memoTaskOf(t *testing.T, wf, run string, memo func() map[string]*common.Payload) *replication.ReplicationTask {
	t.Helper()

	blob, err := serializer.SerializeEvents([]*history.HistoryEvent{
		{
			EventId:   1,
			EventType: enums.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
			Attributes: &history.HistoryEvent_WorkflowExecutionStartedEventAttributes{
				WorkflowExecutionStartedEventAttributes: &history.WorkflowExecutionStartedEventAttributes{
					Memo: &common.Memo{Fields: memo()},
				},
			},
		},
		{
			EventId:   2,
			EventType: enums.EVENT_TYPE_WORKFLOW_PROPERTIES_MODIFIED,
			Attributes: &history.HistoryEvent_WorkflowPropertiesModifiedEventAttributes{
				WorkflowPropertiesModifiedEventAttributes: &history.WorkflowPropertiesModifiedEventAttributes{
					UpsertedMemo: &common.Memo{Fields: memo()},
				},
			},
		},
	})
	require.NoError(t, err)

	return &replication.ReplicationTask{Attributes: &replication.ReplicationTask_HistoryTaskAttributes{
		HistoryTaskAttributes: &replication.HistoryTaskAttributes{NamespaceId: "id-a", WorkflowId: wf, RunId: run, Events: blob},
	}}
}

// stateTask is a workflow state task for run, a scheduler run, whose mutable
// state carries systemMemo in its execution info.
func stateTask(run string) *replication.ReplicationTask {
	return &replication.ReplicationTask{Attributes: &replication.ReplicationTask_SyncWorkflowStateTaskAttributes{
		SyncWorkflowStateTaskAttributes: &replication.SyncWorkflowStateTaskAttributes{
			WorkflowState: &persistence.WorkflowMutableState{
				ExecutionInfo:  &persistence.WorkflowExecutionInfo{NamespaceId: "id-a", WorkflowId: scheduleID(run), Memo: systemMemo()},
				ExecutionState: &persistence.WorkflowExecutionState{RunId: run},
			},
		},
	}}
}

// memosIn returns every memo of the events in blob.
func memosIn(t *testing.T, blob *common.DataBlob) []map[string]*common.Payload {
	t.Helper()

	events, err := serializer.DeserializeEvents(blob)
	require.NoError(t, err)

	return []map[string]*common.Payload{
		events[0].GetWorkflowExecutionStartedEventAttributes().GetMemo().GetFields(),
		events[1].GetWorkflowPropertiesModifiedEventAttributes().GetUpsertedMemo().GetFields(),
	}
}

// A system run's memo is customer data, except for the keys Cloud's server
// reads itself, which stay readable. Every memo of the run is covered: its
// started event's, its upserts, and its mutable state's.
func TestAdminEncryptorSealsSystemRunMemos(t *testing.T) {
	runs := &fakeRuns{system: map[string]bool{"run-a": true}}
	cfg := reverseConfig(realVault(t, crypto.BindingPermissive))
	cfg.Runs = runs
	e := requireAdminEncryptor(t, cfg)

	cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(memoTask(t, "run-a"), stateTask("run-a"))}})

	got := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, cs.RecvMsg(got))
	tasks := got.GetMessages().GetReplicationTasks()

	memos := memosIn(t, tasks[0].GetHistoryTaskAttributes().GetEvents())
	memos = append(memos, tasks[1].GetSyncWorkflowStateTaskAttributes().GetWorkflowState().GetExecutionInfo().GetMemo())
	for i, memo := range memos {
		require.Equal(t, "schedule-info", string(memo["ScheduleInfo"].GetData()), "memo %d: the server's own key stays readable", i)
		require.True(t, isSealed(memo["customer"]), "memo %d: the customer's key is sealed", i)
	}
}

// A server memo key is readable only on the kind of run the server writes it
// on. A schedule's memo is the customer's, so a batch key in it is sealed.
func TestAdminEncryptorSealsOtherRunsServerMemoKeys(t *testing.T) {
	runs := &fakeRuns{system: map[string]bool{"run-a": true}}
	cfg := reverseConfig(realVault(t, crypto.BindingPermissive))
	cfg.Runs = runs
	e := requireAdminEncryptor(t, cfg)

	memo := func() map[string]*common.Payload {
		return map[string]*common.Payload{
			"ScheduleInfo":           payloads("schedule-info").GetPayloads()[0],
			"batch_operation_reason": payloads("customer-reason").GetPayloads()[0],
		}
	}
	cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(memoTaskOf(t, "temporal-sys-scheduler:s", "run-a", memo))}})

	got := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, cs.RecvMsg(got))

	for i, m := range memosIn(t, got.GetMessages().GetReplicationTasks()[0].GetHistoryTaskAttributes().GetEvents()) {
		require.Equal(t, "schedule-info", string(m["ScheduleInfo"].GetData()), "memo %d", i)
		require.True(t, isSealed(m["batch_operation_reason"]), "memo %d: a batch key on a schedule is sealed", i)
	}
}

// Each server memo key is readable only on the runs that write it.
func TestServerMemoKeyScopedToItsRun(t *testing.T) {
	keys := []string{"ScheduleInfo", "WorkerDeploymentMemo", "batch_operation_type", "batch_operation_reason",
		"batch_operation_stats", "batch_operation_visibility_query", "batch_operation_executions", "customer"}
	for wf, readable := range map[string][]string{
		"temporal-sys-scheduler:s":                   {"ScheduleInfo"},
		"temporal-sys-worker-deployment:d":           {"WorkerDeploymentMemo"},
		"temporal-sys-worker-deployment-version:d.b": nil,
		"temporal-sys-other":                         nil,
		"":                                           nil,
		"job-1":                                      {"batch_operation_type", "batch_operation_reason", "batch_operation_stats", "batch_operation_visibility_query", "batch_operation_executions"},
	} {
		for _, key := range keys {
			require.Equal(t, slices.Contains(readable, key), serverMemoKey(wf, key), "workflow %q key %q", wf, key)
		}
	}
}

// Opening mirrors sealing: the customer's memo keys of a system run open, and
// the server's own keys, sealed whole by an older proxy, open too.
func TestAdminEncryptorOpensSystemRunMemos(t *testing.T) {
	v := realVault(t, crypto.BindingPermissive)
	legacy := requireAdminEncryptor(t, reverseConfig(v))
	cs := openStream(t, legacy, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(memoTask(t, "run-a"), stateTask("run-a"))}})
	onWire := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, cs.RecvMsg(onWire))

	cfg := adminConfig(v)
	cfg.Runs = &fakeRuns{system: map[string]bool{"run-a": true}}
	opener := requireAdminEncryptor(t, cfg)
	cs = openStream(t, opener, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{onWire}})
	got := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, cs.RecvMsg(got))
	tasks := got.GetMessages().GetReplicationTasks()

	memos := memosIn(t, tasks[0].GetHistoryTaskAttributes().GetEvents())
	memos = append(memos, tasks[1].GetSyncWorkflowStateTaskAttributes().GetWorkflowState().GetExecutionInfo().GetMemo())
	for i, memo := range memos {
		require.Equal(t, "schedule-info", string(memo["ScheduleInfo"].GetData()), "memo %d", i)
		require.Equal(t, "customer-memo", string(memo["customer"].GetData()), "memo %d", i)
	}
}

// watchInput is the input of a system run holding a customer failure inside a
// server proto type: the scheduler's record of a workflow it watched fail.
func watchInput(t *testing.T, f *failure.Failure) *common.Payloads {
	t.Helper()

	p, err := converter.NewProtoPayloadConverter().ToPayload(&schedulespb.WatchWorkflowResponse{
		ResultFailure: &schedulespb.WatchWorkflowResponse_Failure{Failure: f},
	})
	require.NoError(t, err)

	return &common.Payloads{Payloads: []*common.Payload{p}}
}

// watchFailureIn decodes the failure watchInput put in the first event of blob.
func watchFailureIn(t *testing.T, blob *common.DataBlob) *failure.Failure {
	t.Helper()

	ps := inputInBlob(t, blob).GetPayloads()
	require.Len(t, ps, 1)
	require.False(t, isSealed(ps[0]), "the system run's outer payload is readable")

	watch := &schedulespb.WatchWorkflowResponse{}
	require.NoError(t, converter.NewProtoPayloadConverter().FromPayload(ps[0], watch))

	return watch.GetFailure()
}

// A customer failure nested in a system run's payload is encoded and sealed
// like any customer failure when failures are sealed, and restored on the way
// back in.
func TestAdminEncryptorSealsFailuresNestedInSystemPayloads(t *testing.T) {
	want := appFailure("secret message", "secret stack")
	v := realVault(t, crypto.BindingPermissive)

	sealCfg := reverseConfig(v)
	sealCfg.EncodeFailures = true
	sealCfg.Runs = &fakeRuns{system: map[string]bool{"run-a": true}}
	sealer := requireAdminEncryptor(t, sealCfg)
	cs := openStream(t, sealer, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(
			historyTask(t, "run-a", watchInput(t, proto.Clone(want).(*failure.Failure))),
		)}})
	onWire := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, cs.RecvMsg(onWire))
	requireFailureSealed(t, watchFailureIn(t, onWire.GetMessages().GetReplicationTasks()[0].GetHistoryTaskAttributes().GetEvents()))

	openCfg := adminConfig(v)
	openCfg.Runs = &fakeRuns{system: map[string]bool{"run-a": true}}
	opener := requireAdminEncryptor(t, openCfg)
	cs = openStream(t, opener, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{onWire}})
	got := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, cs.RecvMsg(got))

	restored := watchFailureIn(t, got.GetMessages().GetReplicationTasks()[0].GetHistoryTaskAttributes().GetEvents())
	require.True(t, proto.Equal(want, restored), "got %v", restored)
}

// failedHistoryTask is a history task of run whose one event is an activity
// task failed event carrying f.
func failedHistoryTask(t *testing.T, run string, f *failure.Failure) *replication.ReplicationTask {
	t.Helper()

	task := historyTask(t, run, nil)
	task.GetHistoryTaskAttributes().Events = failedEventBlob(t, f)

	return task
}

// A system run's own failure, top level in its history, is encoded and sealed
// like a customer run's when failures are sealed: its encoded attributes hold
// the text, so they are not the system run's to leave readable. It is
// restored on the way back in.
func TestAdminEncryptorSealsSystemRunFailures(t *testing.T) {
	want := appFailure("secret message", "secret stack")
	v := realVault(t, crypto.BindingPermissive)

	sealCfg := reverseConfig(v)
	sealCfg.EncodeFailures = true
	sealCfg.Runs = &fakeRuns{system: map[string]bool{"run-a": true}}
	sealer := requireAdminEncryptor(t, sealCfg)
	cs := openStream(t, sealer, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(
			failedHistoryTask(t, "run-a", proto.Clone(want).(*failure.Failure)),
		)}})
	onWire := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, cs.RecvMsg(onWire))
	requireFailureSealed(t, failureInBlob(t, onWire.GetMessages().GetReplicationTasks()[0].GetHistoryTaskAttributes().GetEvents()))

	openCfg := adminConfig(v)
	openCfg.Runs = &fakeRuns{system: map[string]bool{"run-a": true}}
	opener := requireAdminEncryptor(t, openCfg)
	cs = openStream(t, opener, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{onWire}})
	got := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, cs.RecvMsg(got))

	restored := failureInBlob(t, got.GetMessages().GetReplicationTasks()[0].GetHistoryTaskAttributes().GetEvents())
	require.True(t, proto.Equal(want, restored), "got %v", restored)
}

// computeInput is the input of a worker deployment version run's compute
// config update, whose provider and scaler details the server reads.
func computeInput(t *testing.T) *common.Payloads {
	t.Helper()

	p, err := converter.NewProtoPayloadConverter().ToPayload(&deploymentspb.UpdateComputeConfigArgs{
		UpsertScalingGroups: map[string]*computepb.ComputeConfigScalingGroupUpdate{"g": {
			ScalingGroup: &computepb.ComputeConfigScalingGroup{
				Provider: &computepb.ComputeProvider{Type: "provider", Details: payloads("provider-details").GetPayloads()[0]},
				Scaler:   &computepb.ComputeScaler{Type: "scaler", Details: payloads("scaler-details").GetPayloads()[0]},
			},
		}},
	})
	require.NoError(t, err)

	return &common.Payloads{Payloads: []*common.Payload{p}}
}

// The server reads a compute provider's and scaler's details itself, so inside
// a system run they stay readable, while a customer run's payload is sealed
// whole as ever.
func TestAdminEncryptorLeavesComputeDetailsReadable(t *testing.T) {
	cfg := reverseConfig(realVault(t, crypto.BindingPermissive))
	cfg.Runs = &fakeRuns{system: map[string]bool{"run-a": true}}
	e := requireAdminEncryptor(t, cfg)

	cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(
			historyTask(t, "run-a", computeInput(t)),
			historyTask(t, "run-b", computeInput(t)),
		)}})
	got := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, cs.RecvMsg(got))
	tasks := got.GetMessages().GetReplicationTasks()

	ps := inputInBlob(t, tasks[0].GetHistoryTaskAttributes().GetEvents()).GetPayloads()
	require.Len(t, ps, 1)
	require.False(t, isSealed(ps[0]))
	args := &deploymentspb.UpdateComputeConfigArgs{}
	require.NoError(t, converter.NewProtoPayloadConverter().FromPayload(ps[0], args))
	group := args.GetUpsertScalingGroups()["g"].GetScalingGroup()
	require.Equal(t, "provider-details", string(group.GetProvider().GetDetails().GetData()))
	require.Equal(t, "scaler-details", string(group.GetScaler().GetDetails().GetData()))

	require.Equal(t, 1, sealedCount(inputInBlob(t, tasks[1].GetHistoryTaskAttributes().GetEvents())))
}

// eventsTask is a history task for run in namespace id-a carrying events.
func eventsTask(t *testing.T, run string, events ...*history.HistoryEvent) *replication.ReplicationTask {
	t.Helper()

	blob, err := serializer.SerializeEvents(events)
	require.NoError(t, err)

	return &replication.ReplicationTask{
		Attributes: &replication.ReplicationTask_HistoryTaskAttributes{
			HistoryTaskAttributes: &replication.HistoryTaskAttributes{
				NamespaceId: "id-a",
				WorkflowId:  "wf-" + run,
				RunId:       run,
				Events:      blob,
			},
		},
	}
}

// signaledEvent is a signaled event whose input is ps.
func signaledEvent(id int64, ps ...*common.Payload) *history.HistoryEvent {
	return &history.HistoryEvent{
		EventId:   id,
		EventType: enums.EVENT_TYPE_WORKFLOW_EXECUTION_SIGNALED,
		Attributes: &history.HistoryEvent_WorkflowExecutionSignaledEventAttributes{
			WorkflowExecutionSignaledEventAttributes: &history.WorkflowExecutionSignaledEventAttributes{
				SignalName: "s",
				Input:      &common.Payloads{Payloads: ps},
			},
		},
	}
}

// terminatedEvent is a terminated event whose details are ps.
func terminatedEvent(id int64, ps ...*common.Payload) *history.HistoryEvent {
	return &history.HistoryEvent{
		EventId:   id,
		EventType: enums.EVENT_TYPE_WORKFLOW_EXECUTION_TERMINATED,
		Attributes: &history.HistoryEvent_WorkflowExecutionTerminatedEventAttributes{
			WorkflowExecutionTerminatedEventAttributes: &history.WorkflowExecutionTerminatedEventAttributes{
				Details: &common.Payloads{Payloads: ps},
			},
		},
	}
}

// startedEvent is a started event whose input is ps.
func startedEvent(id int64, ps ...*common.Payload) *history.HistoryEvent {
	return &history.HistoryEvent{
		EventId:   id,
		EventType: enums.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
		Attributes: &history.HistoryEvent_WorkflowExecutionStartedEventAttributes{
			WorkflowExecutionStartedEventAttributes: &history.WorkflowExecutionStartedEventAttributes{
				Input: &common.Payloads{Payloads: ps},
			},
		},
	}
}

// markerEvent is a side effect marker whose data detail is ps, with a header
// holding one json/plain value.
func markerEvent(id int64, ps ...*common.Payload) *history.HistoryEvent {
	return &history.HistoryEvent{
		EventId:   id,
		EventType: enums.EVENT_TYPE_MARKER_RECORDED,
		Attributes: &history.HistoryEvent_MarkerRecordedEventAttributes{
			MarkerRecordedEventAttributes: &history.MarkerRecordedEventAttributes{
				MarkerName: "SideEffect",
				Details:    map[string]*common.Payloads{"data": {Payloads: ps}},
			},
		},
	}
}

// activityCompletedEvent is an activity completed event whose result is ps.
func activityCompletedEvent(id int64, ps ...*common.Payload) *history.HistoryEvent {
	return &history.HistoryEvent{
		EventId:   id,
		EventType: enums.EVENT_TYPE_ACTIVITY_TASK_COMPLETED,
		Attributes: &history.HistoryEvent_ActivityTaskCompletedEventAttributes{
			ActivityTaskCompletedEventAttributes: &history.ActivityTaskCompletedEventAttributes{
				Result: &common.Payloads{Payloads: ps},
			},
		},
	}
}

// protoJSON encodes m as a json/protobuf payload.
func protoJSON(t *testing.T, m proto.Message) *common.Payload {
	t.Helper()

	p, err := converter.NewProtoJSONPayloadConverter().ToPayload(m)
	require.NoError(t, err)

	return p
}

// wrappedPlain is a json/protobuf Payloads wrapping a json/protobuf Payloads
// wrapping a json/plain payload holding an email address.
func wrappedPlain(t *testing.T) *common.Payload {
	t.Helper()

	inner := protoJSON(t, &common.Payloads{Payloads: []*common.Payload{plainPayload(`{"email":"alice@example.com"}`)}})
	return protoJSON(t, &common.Payloads{Payloads: []*common.Payload{inner}})
}

// sealSystemTask streams task through a sealing encryptor for which run-a is
// a system run, and returns the task as it reached the wire.
func sealSystemTask(t *testing.T, v Vault, task *replication.ReplicationTask) *replication.ReplicationTask {
	t.Helper()

	cfg := reverseConfig(v)
	cfg.Runs = &fakeRuns{system: map[string]bool{"run-a": true}}
	return streamTask(t, requireAdminEncryptor(t, cfg), task)
}

// streamTask streams task through e and returns the task that came out.
func streamTask(t *testing.T, e *AdminEncryptor, task *replication.ReplicationTask) *replication.ReplicationTask {
	t.Helper()

	cs := openStream(t, e, &fakeClientStream{ctx: t.Context(), err: io.EOF,
		recv: []*adminservice.StreamWorkflowReplicationMessagesResponse{streamMessages(task)}})
	got := new(adminservice.StreamWorkflowReplicationMessagesResponse)
	require.NoError(t, cs.RecvMsg(got))

	tasks := got.GetMessages().GetReplicationTasks()
	require.Len(t, tasks, 1)
	return tasks[0]
}

// eventsOf decodes the events of a history task.
func eventsOf(t *testing.T, task *replication.ReplicationTask) []*history.HistoryEvent {
	t.Helper()

	events, err := serializer.DeserializeEvents(task.GetHistoryTaskAttributes().GetEvents())
	require.NoError(t, err)

	return events
}

func TestAdminEncryptorSealsSystemRunSignals(t *testing.T) {
	task := sealSystemTask(t, realVault(t, crypto.BindingPermissive),
		eventsTask(t, "run-a", signaledEvent(1, plainPayload(`{"email":"alice@example.com"}`))))

	in := eventsOf(t, task)[0].GetWorkflowExecutionSignaledEventAttributes().GetInput()
	require.Equal(t, 1, sealedCount(in))
	require.NotContains(t, string(task.GetHistoryTaskAttributes().GetEvents().GetData()), "alice")
}

func TestAdminEncryptorSealsSystemRunTerminateDetails(t *testing.T) {
	task := sealSystemTask(t, realVault(t, crypto.BindingPermissive),
		eventsTask(t, "run-a", terminatedEvent(1, plainPayload(`"terminated by alice"`))))

	details := eventsOf(t, task)[0].GetWorkflowExecutionTerminatedEventAttributes().GetDetails()
	require.Equal(t, 1, sealedCount(details))
	require.NotContains(t, string(task.GetHistoryTaskAttributes().GetEvents().GetData()), "alice")
}

// An older batch run's params are a json/plain input, which the server does
// not read across clusters.
func TestAdminEncryptorSealsSystemRunPlainInput(t *testing.T) {
	task := sealSystemTask(t, realVault(t, crypto.BindingPermissive),
		eventsTask(t, "run-a", startedEvent(1, plainPayload(`{"Reason":"alice"}`))))

	in := eventsOf(t, task)[0].GetWorkflowExecutionStartedEventAttributes().GetInput()
	require.Equal(t, 1, sealedCount(in))
	require.NotContains(t, string(task.GetHistoryTaskAttributes().GetEvents().GetData()), "alice")
}

func TestAdminEncryptorSealsUnlistedTypesOnSystemRuns(t *testing.T) {
	task := sealSystemTask(t, realVault(t, crypto.BindingPermissive), eventsTask(t, "run-a",
		signaledEvent(1, protoJSON(t, &common.WorkflowType{Name: "alice"})),
		signaledEvent(2, undecodableSystemInput().GetPayloads()[0]),
	))

	for i, e := range eventsOf(t, task) {
		require.Equal(t, 1, sealedCount(e.GetWorkflowExecutionSignaledEventAttributes().GetInput()), "event %d", i)
	}
	require.NotContains(t, string(task.GetHistoryTaskAttributes().GetEvents().GetData()), "alice")
}

// Every payload sealed whole on a system run is counted with the reason, the
// ones inside a wrapper and the wrappers sealed for being malformed too, and a
// payload sealed whole is not also counted as passed.
func TestAdminEncryptorCountsSealedSystemPayloads(t *testing.T) {
	garbage := typedPayload(converter.MetadataEncodingProtoJSON, payloadsName)
	garbage.Data = []byte(`not json, alice`)

	for name, tc := range map[string]struct {
		p      *common.Payload
		sealed []string
		passed []string
	}{
		"unlisted position":      {plainPayload(`"alice"`), []string{"id-a/unlisted_position"}, nil},
		"unlisted type":          {protoJSON(t, &common.WorkflowType{Name: "alice"}), []string{"id-a/unlisted_type"}, nil},
		"wrapped plain":          {wrappedPlain(t), []string{"id-a/unlisted_position"}, []string{"id-a"}},
		"wrapped unlisted type":  {protoJSON(t, &common.Payloads{Payloads: []*common.Payload{protoJSON(t, &common.WorkflowType{Name: "alice"})}}), []string{"id-a/unlisted_type"}, []string{"id-a"}},
		"undecodable wrapper":    {garbage, []string{"id-a/unlisted_type"}, nil},
		"unknown fields wrapper": {unknownFieldsWrapper(t), []string{"id-a/unlisted_type"}, nil},
		"too deep wrapper":       {deepWrapper(t), []string{"id-a/unlisted_type"}, []string{"id-a"}},
		"undecodable listed":     {staleWatchRequest(t), []string{"id-a/undecodable"}, nil},
		"wrapped undecodable":    {protoJSON(t, &common.Payloads{Payloads: []*common.Payload{staleWatchRequest(t)}}), []string{"id-a/undecodable"}, []string{"id-a"}},
	} {
		t.Run(name, func(t *testing.T) {
			obs := &recordingRunObserver{}
			cfg := reverseConfig(realVault(t, crypto.BindingPermissive))
			cfg.Runs = &fakeRuns{system: map[string]bool{"run-a": true}}
			cfg.RunObserver = obs
			streamTask(t, requireAdminEncryptor(t, cfg), eventsTask(t, "run-a", signaledEvent(1, tc.p)))

			require.Equal(t, tc.sealed, obs.sealed)
			require.Equal(t, tc.passed, obs.passed)
		})
	}
}

func TestAdminEncryptorSealsPlainDataWrappedOnSystemRuns(t *testing.T) {
	task := sealSystemTask(t, realVault(t, crypto.BindingPermissive),
		eventsTask(t, "run-a", signaledEvent(1, wrappedPlain(t))))
	require.NotContains(t, string(task.GetHistoryTaskAttributes().GetEvents().GetData()), "alice")

	in := eventsOf(t, task)[0].GetWorkflowExecutionSignaledEventAttributes().GetInput()
	require.Equal(t, 0, sealedCount(in), "the outer wrapper stays readable")

	pc := converter.NewProtoJSONPayloadConverter()
	outer := &common.Payloads{}
	require.NoError(t, pc.FromPayload(in.GetPayloads()[0], outer))
	require.Len(t, outer.GetPayloads(), 1)
	require.False(t, isSealed(outer.GetPayloads()[0]), "the inner wrapper stays readable")

	inner := &common.Payloads{}
	require.NoError(t, pc.FromPayload(outer.GetPayloads()[0], inner))
	require.Equal(t, 1, sealedCount(inner), "the plain payload inside is sealed")
}

func TestAdminEncryptorKeepsMarkersAndActivityResultsReadable(t *testing.T) {
	events := []*history.HistoryEvent{
		markerEvent(1, plainPayload(`"side effect"`)),
		activityCompletedEvent(2, plainPayload(`{"PageToken":"x"}`)),
	}
	task := sealSystemTask(t, realVault(t, crypto.BindingPermissive), eventsTask(t, "run-a", events...))

	got := eventsOf(t, task)
	require.Len(t, got, len(events))
	for i := range events {
		require.True(t, proto.Equal(events[i], got[i]), "event %d: got %v", i, got[i])
	}
}

// allowListEvents is one of each kind of event the allow list tests seal.
func allowListEvents(t *testing.T) []*history.HistoryEvent {
	t.Helper()

	return []*history.HistoryEvent{
		signaledEvent(1, plainPayload(`{"email":"alice@example.com"}`)),
		terminatedEvent(2, plainPayload(`"terminated by alice"`)),
		startedEvent(3, plainPayload(`{"Reason":"alice"}`)),
		signaledEvent(4, protoJSON(t, &common.WorkflowType{Name: "alice"})),
		signaledEvent(5, undecodableSystemInput().GetPayloads()[0]),
		signaledEvent(6, wrappedPlain(t)),
		markerEvent(7, plainPayload(`"side effect"`)),
		activityCompletedEvent(8, plainPayload(`{"PageToken":"x"}`)),
		startedEvent(9, scheduleInput(t).GetPayloads()...),
		signaledEvent(10, protoJSON(t, &common.Payloads{Payloads: undecodableSystemInput().GetPayloads()})),
	}
}

// Opening is the exact inverse of sealing, for what was sealed whole, what
// was sealed inside a wrapper, and what stayed readable.
func TestAdminEncryptorSystemRunAllowListRoundTrips(t *testing.T) {
	v := realVault(t, crypto.BindingPermissive)
	want := allowListEvents(t)
	onWire := sealSystemTask(t, v, eventsTask(t, "run-a", want...))
	require.NotContains(t, string(onWire.GetHistoryTaskAttributes().GetEvents().GetData()), "alice")

	cfg := adminConfig(v)
	cfg.Runs = &fakeRuns{system: map[string]bool{"run-a": true}}
	got := eventsOf(t, streamTask(t, requireAdminEncryptor(t, cfg), onWire))

	require.Len(t, got, len(want))
	for i := range want {
		require.True(t, proto.Equal(want[i], got[i]), "event %d: want %v, got %v", i, want[i], got[i])
	}
}

// Payloads are visited up to ConcurrencyLimit at a time, so the position of
// each is told from its own visit's context: a marker's details entries,
// visited at once, are each readable, and its header is not.
func TestAdminEncryptorSystemRunAllowListConcurrent(t *testing.T) {
	marker := markerEvent(1, plainPayload(`"data"`))
	attrs := marker.GetMarkerRecordedEventAttributes()
	for _, k := range []string{"version", "change-id", "result"} {
		attrs.Details[k] = &common.Payloads{Payloads: []*common.Payload{plainPayload(`"` + k + `"`)}}
	}
	attrs.Header = &common.Header{Fields: map[string]*common.Payload{"h": plainPayload(`"header"`)}}
	events := &history.History{Events: []*history.HistoryEvent{
		marker,
		signaledEvent(2, plainPayload(`"signal"`), protoJSON(t, &common.WorkflowType{Name: "type"})),
		activityCompletedEvent(3, plainPayload(`"result of activity"`)),
	}}

	// got is each payload's reason, empty for a readable one.
	var (
		mu  sync.Mutex
		got = map[string]string{}
	)
	require.NoError(t, proxy.VisitPayloads(t.Context(), events, proxy.VisitPayloadsOptions{
		ConcurrencyLimit: 4,
		Visitor: func(vctx *proxy.VisitPayloadsContext, ps []*common.Payload) ([]*common.Payload, error) {
			for _, p := range ps {
				readable, reason := systemReadable(vctx, p)
				if readable != (reason == "") {
					return nil, fmt.Errorf("readable %t with reason %q", readable, reason)
				}
				mu.Lock()
				got[string(p.GetData())] = reason
				mu.Unlock()
			}
			return ps, nil
		},
	}))

	require.Equal(t, map[string]string{
		`"data"`:               "",
		`"version"`:            "",
		`"change-id"`:          "",
		`"result"`:             "",
		`"header"`:             unlistedPosition,
		`"signal"`:             unlistedPosition,
		`{"name":"type"}`:      unlistedType,
		`"result of activity"`: "",
	}, got)
}

// unknownFieldsWrapper is a binary/protobuf Payloads holding a json/plain
// payload, with a field this proxy's protos do not know.
func unknownFieldsWrapper(t *testing.T) *common.Payload {
	t.Helper()

	data, err := proto.Marshal(&common.Payloads{Payloads: []*common.Payload{plainPayload(`{"email":"alice@example.com"}`)}})
	require.NoError(t, err)

	p := typedPayload(converter.MetadataEncodingProto, payloadsName)
	p.Data = append(data, unknownField()...)
	return p
}

// staleWatchRequest is the input of a scheduler's WatchWorkflow activity as
// server v1.19 wrote it, with fields 1 and 2 (a namespace and its ID) that
// the server's protos have since removed.
func staleWatchRequest(t *testing.T) *common.Payload {
	t.Helper()

	p, err := converter.NewProtoPayloadConverter().ToPayload(&schedulespb.WatchWorkflowRequest{
		Execution: &common.WorkflowExecution{WorkflowId: "wf"}, FirstExecutionRunId: "run", LongPoll: true,
	})
	require.NoError(t, err)

	var stale []byte
	stale = protowire.AppendTag(stale, 1, protowire.BytesType)
	stale = protowire.AppendString(stale, "default")
	stale = protowire.AppendTag(stale, 2, protowire.BytesType)
	stale = protowire.AppendString(stale, "namespace-id")
	p.Data = append(stale, p.GetData()...)

	return p
}

// activityScheduledEvent is an activity scheduled event whose input is ps.
func activityScheduledEvent(id int64, ps ...*common.Payload) *history.HistoryEvent {
	return &history.HistoryEvent{
		EventId:   id,
		EventType: enums.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED,
		Attributes: &history.HistoryEvent_ActivityTaskScheduledEventAttributes{
			ActivityTaskScheduledEventAttributes: &history.ActivityTaskScheduledEventAttributes{
				ActivityId:   "1",
				ActivityType: &common.ActivityType{Name: "WatchWorkflow"},
				Input:        &common.Payloads{Payloads: ps},
			},
		},
	}
}

// A listed type the proxy cannot decode, such as a WatchWorkflowRequest an
// older server wrote with fields since removed, is sealed whole on a system
// run rather than failing the message, counted as undecodable, and opening
// gives back the bytes that were sealed.
func TestAdminEncryptorSealsUndecodableListedTypeWhole(t *testing.T) {
	v := realVault(t, crypto.BindingPermissive)
	want := activityScheduledEvent(1, staleWatchRequest(t))

	obs := &recordingRunObserver{}
	cfg := reverseConfig(v)
	cfg.Runs = &fakeRuns{system: map[string]bool{"run-a": true}}
	cfg.RunObserver = obs
	onWire := streamTask(t, requireAdminEncryptor(t, cfg), eventsTask(t, "run-a", want))

	in := eventsOf(t, onWire)[0].GetActivityTaskScheduledEventAttributes().GetInput()
	require.Equal(t, 1, sealedCount(in))
	require.Equal(t, []string{"id-a/undecodable"}, obs.sealed)
	require.Empty(t, obs.passed)

	openCfg := adminConfig(v)
	openCfg.Runs = &fakeRuns{system: map[string]bool{"run-a": true}}
	got := eventsOf(t, streamTask(t, requireAdminEncryptor(t, openCfg), onWire))
	require.Len(t, got, 1)
	require.Equal(t, want.GetActivityTaskScheduledEventAttributes().GetInput().GetPayloads()[0].GetData(),
		got[0].GetActivityTaskScheduledEventAttributes().GetInput().GetPayloads()[0].GetData())
	require.True(t, proto.Equal(want, got[0]), "want %v, got %v", want, got[0])
}

// deepWrapper is a json/plain payload wrapped in a json/protobuf Payloads
// two more times than maxWrapperDepth allows looking through.
func deepWrapper(t *testing.T) *common.Payload {
	t.Helper()

	p := plainPayload(`{"email":"alice@example.com"}`)
	for range maxWrapperDepth + 2 {
		p = protoJSON(t, &common.Payloads{Payloads: []*common.Payload{p}})
	}
	return p
}

// A wrapper is not a listed type, so one the proxy cannot see through on a
// system run is sealed whole rather than failing the message: anyone who can
// signal the run could otherwise stall replication. Opening restores it.
func TestAdminEncryptorSealsBadWrappersOnSystemRuns(t *testing.T) {
	// Claims to be a json/protobuf Payloads but does not decode.
	garbage := typedPayload(converter.MetadataEncodingProtoJSON, payloadsName)
	garbage.Data = []byte(`not json, alice`)

	for name, tc := range map[string]struct {
		p *common.Payload
		// readable is how many wrappers stay readable around the sealed one.
		readable int
	}{
		"undecodable":    {garbage, 0},
		"unknown fields": {unknownFieldsWrapper(t), 0},
		"too deep":       {deepWrapper(t), maxWrapperDepth},
	} {
		t.Run(name, func(t *testing.T) {
			v := realVault(t, crypto.BindingPermissive)
			want := signaledEvent(1, tc.p)
			onWire := sealSystemTask(t, v, eventsTask(t, "run-a", want))
			require.NotContains(t, string(onWire.GetHistoryTaskAttributes().GetEvents().GetData()), "alice")

			p := eventsOf(t, onWire)[0].GetWorkflowExecutionSignaledEventAttributes().GetInput().GetPayloads()[0]
			for i := range tc.readable {
				require.False(t, isSealed(p), "wrapper %d stays readable", i)
				inner := &common.Payloads{}
				require.NoError(t, converter.NewProtoJSONPayloadConverter().FromPayload(p, inner))
				require.Len(t, inner.GetPayloads(), 1)
				p = inner.GetPayloads()[0]
			}
			require.True(t, isSealed(p), "the wrapper past %d readable ones is sealed whole", tc.readable)

			cfg := adminConfig(v)
			cfg.Runs = &fakeRuns{system: map[string]bool{"run-a": true}}
			got := eventsOf(t, streamTask(t, requireAdminEncryptor(t, cfg), onWire))
			require.Len(t, got, 1)
			require.True(t, proto.Equal(want, got[0]), "want %v, got %v", want, got[0])
		})
	}
}
