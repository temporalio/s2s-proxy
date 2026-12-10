package proxy

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	namespacepb "go.temporal.io/api/namespace/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/server/api/adminservice/v1"
	enumsspb "go.temporal.io/server/api/enums/v1"
	replicationpb "go.temporal.io/server/api/replication/v1"
	"go.temporal.io/server/common/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/temporalio/s2s-proxy/config"
)

const (
	fieldPreservationRPCID      = "11111111-1111-1111-1111-111111111111"
	fieldPreservationRPCOtherID = "22222222-2222-2222-2222-222222222222"
)

func (s *adminserviceSuite) TestNamespaceFieldPreservationQueued() {
	for _, tc := range []struct {
		name       string
		configured bool
		absent     bool
	}{
		{name: "preserves by task UUID and deduplicates", configured: true},
		{name: "uses creation defaults for an absent receiver on create and update", configured: true, absent: true},
		{name: "passes through without a policy"},
	} {
		s.Run(tc.name, func() {
			receiver := &namespaceFieldRPCDescriber{describe: func(_ context.Context, id string) (*workflowservice.DescribeNamespaceResponse, error) {
				if tc.absent && id == fieldPreservationRPCID {
					return nil, serviceerror.ToStatus(serviceerror.NewNamespaceNotFound(id)).Err()
				}
				return fieldPreservationRPCReadback(id, id, "receiver"), nil
			}}
			olderTask := fieldPreservationRPCTask(fieldPreservationRPCID)
			olderTask.GetNamespaceTaskAttributes().NamespaceOperation = enumsspb.NAMESPACE_OPERATION_CREATE
			olderTask.GetNamespaceTaskAttributes().Info.Id = ""
			olderTask.SourceTaskId = 35
			otherTask := fieldPreservationRPCTask(fieldPreservationRPCOtherID)
			otherTask.GetNamespaceTaskAttributes().Info.Name = "shipments"
			otherTask.SourceTaskId = 36
			nonNamespace := &replicationpb.ReplicationTask{
				TaskType: enumsspb.REPLICATION_TASK_TYPE_TASK_QUEUE_USER_DATA, SourceTaskId: 37,
				Attributes: &replicationpb.ReplicationTask_TaskQueueUserDataAttributes{
					TaskQueueUserDataAttributes: &replicationpb.TaskQueueUserDataAttributes{NamespaceId: "33333333-3333-3333-3333-333333333333"},
				},
			}
			newerTask := fieldPreservationRPCTask(fieldPreservationRPCID)
			if !tc.absent {
				newerTask.GetNamespaceTaskAttributes().ReplicationConfig = replicationConfig("sender", "sender")
			}
			newerTask.SourceTaskId = 38
			resp := fieldPreservationRPCPage(olderTask, otherTask, nonNamespace, newerTask)
			want := proto.CloneOf(resp)
			var wantReads []string
			if tc.configured {
				wantReads = []string{fieldPreservationRPCID, fieldPreservationRPCOtherID}
				for _, task := range want.Messages.ReplicationTasks {
					attrs := task.GetNamespaceTaskAttributes()
					if attrs == nil {
						continue
					}
					if tc.absent && attrs.GetId() == fieldPreservationRPCID {
						attrs.Info.Description = ""
						delete(attrs.Info.Data, "team.owner")
						continue
					}
					attrs.Info.Description = attrs.GetId()
					attrs.Info.Data["team.owner"] = "receiver"
				}
			}

			ctx := s.T().Context()
			req := &adminservice.GetNamespaceReplicationMessagesRequest{LastRetrievedMessageId: 34}
			s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(ctx, req).Return(resp, nil)
			server := s.namespaceFieldPreservationRPCServer(receiver, tc.configured)
			got, err := server.GetNamespaceReplicationMessages(ctx, req)
			s.Require().NoError(err)
			s.True(proto.Equal(want, got), "response = %v, want %v", got, want)
			s.ElementsMatch(wantReads, receiver.requestedIDs())
		})
	}
}

func (s *adminserviceSuite) TestNamespaceFieldPreservationQueuedRejectsMalformedBatch() {
	for _, tc := range []struct {
		name   string
		damage func(*replicationpb.ReplicationTask)
	}{
		{name: "missing namespace attributes", damage: func(task *replicationpb.ReplicationTask) {
			task.Attributes = nil
		}},
		{name: "missing snapshot", damage: func(task *replicationpb.ReplicationTask) {
			task.GetNamespaceTaskAttributes().Info = nil
		}},
		{name: "missing outer UUID", damage: func(task *replicationpb.ReplicationTask) {
			task.GetNamespaceTaskAttributes().Id = ""
		}},
		{name: "malformed outer UUID", damage: func(task *replicationpb.ReplicationTask) {
			task.GetNamespaceTaskAttributes().Id = "orders"
			task.GetNamespaceTaskAttributes().Info.Id = ""
		}},
		{name: "conflicting inner UUID", damage: func(task *replicationpb.ReplicationTask) {
			task.GetNamespaceTaskAttributes().Info.Id = fieldPreservationRPCID
		}},
	} {
		s.Run(tc.name, func() {
			receiver := &namespaceFieldRPCDescriber{}
			malformed := fieldPreservationRPCTask(fieldPreservationRPCOtherID)
			tc.damage(malformed)
			resp := fieldPreservationRPCPage(fieldPreservationRPCTask(fieldPreservationRPCID), malformed)
			original := proto.CloneOf(resp)

			ctx := s.T().Context()
			req := &adminservice.GetNamespaceReplicationMessagesRequest{}
			s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(ctx, req).Return(resp, nil)
			server := s.namespaceFieldPreservationRPCServer(receiver, true)
			got, err := server.GetNamespaceReplicationMessages(ctx, req)
			s.Equal(codes.Unavailable, status.Code(err))
			s.Nil(got)
			s.True(proto.Equal(original, resp), "response changed to %v", resp)
			s.Empty(receiver.requestedIDs())
		})
	}
}

func (s *adminserviceSuite) TestNamespaceFieldPreservationQueuedRetriesReceiverReads() {
	firstRead := make(chan struct{})
	var signalFirstRead sync.Once
	var revision atomic.Int32
	receiver := &namespaceFieldRPCDescriber{describe: func(ctx context.Context, id string) (*workflowservice.DescribeNamespaceResponse, error) {
		if rev := revision.Load(); rev > 0 {
			return fieldPreservationRPCReadback(id, fmt.Sprintf("edited revision %d", rev), "new owner"), nil
		}
		if id == fieldPreservationRPCID {
			signalFirstRead.Do(func() { close(firstRead) })
			return fieldPreservationRPCReadback(id, "old description", "old owner"), nil
		}
		select {
		case <-firstRead:
			return nil, status.Error(codes.PermissionDenied, "receiver denied the lookup")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	resp := fieldPreservationRPCPage(fieldPreservationRPCTask(fieldPreservationRPCID), fieldPreservationRPCTask(fieldPreservationRPCOtherID))
	original := proto.CloneOf(resp)

	ctx, cancel := context.WithTimeout(s.T().Context(), 5*time.Second)
	defer cancel()
	req := &adminservice.GetNamespaceReplicationMessagesRequest{LastRetrievedMessageId: 34}
	s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(ctx, req).Return(resp, nil)
	server := s.namespaceFieldPreservationRPCServer(receiver, true)
	got, err := server.GetNamespaceReplicationMessages(ctx, req)
	s.Equal(codes.PermissionDenied, status.Code(err))
	s.ErrorContains(err, fieldPreservationRPCOtherID)
	s.Nil(got)
	s.True(proto.Equal(original, resp), "response changed to %v", resp)
	s.ElementsMatch([]string{fieldPreservationRPCID, fieldPreservationRPCOtherID}, receiver.requestedIDs())

	wantReads := []string{fieldPreservationRPCID, fieldPreservationRPCOtherID}
	for rev := int32(1); rev <= 2; rev++ {
		revision.Store(rev)
		retryResp := proto.CloneOf(original)
		want := proto.CloneOf(original)
		for _, task := range want.Messages.ReplicationTasks {
			info := task.GetNamespaceTaskAttributes().Info
			info.Description = fmt.Sprintf("edited revision %d", rev)
			info.Data["team.owner"] = "new owner"
		}
		s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(ctx, req).Return(retryResp, nil)
		got, err := server.GetNamespaceReplicationMessages(ctx, req)
		s.Require().NoError(err)
		s.True(proto.Equal(want, got), "response = %v, want %v", got, want)
		wantReads = append(wantReads, fieldPreservationRPCID, fieldPreservationRPCOtherID)
		s.ElementsMatch(wantReads, receiver.requestedIDs())
	}
}

func (s *adminserviceSuite) TestNamespaceFieldPreservationQueuedLookupBudget() {
	const pageSize = 100
	const concurrency = 8
	starts := make(chan time.Time, pageSize)
	release := make(chan struct{})
	var inFlight atomic.Int32
	var exceededLimit atomic.Bool
	ctx, cancel := context.WithTimeout(s.T().Context(), 6*time.Second)
	defer cancel()
	receiver := &namespaceFieldRPCDescriber{describe: func(ctx context.Context, id string) (*workflowservice.DescribeNamespaceResponse, error) {
		if inFlight.Add(1) > concurrency {
			exceededLimit.Store(true)
		}
		defer inFlight.Add(-1)
		deadline, _ := ctx.Deadline()
		starts <- deadline
		select {
		case <-release:
			return fieldPreservationRPCReadback(id, "receiver", "new owner"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	tasks := make([]*replicationpb.ReplicationTask, 0, pageSize)
	for i := range pageSize {
		tasks = append(tasks, fieldPreservationRPCTask(fmt.Sprintf("00000000-0000-0000-0000-%012d", i)))
	}
	page := fieldPreservationRPCPage(tasks...)
	req := &adminservice.GetNamespaceReplicationMessagesRequest{}
	s.adminClientMock.EXPECT().GetNamespaceReplicationMessages(ctx, req).Return(page, nil)
	result := make(chan error, 1)
	server := s.namespaceFieldPreservationRPCServer(receiver, true)
	startedAt := time.Now()
	go func() {
		_, err := server.GetNamespaceReplicationMessages(ctx, req)
		result <- err
	}()
	var deadline time.Time
	for i := range concurrency {
		select {
		case start := <-starts:
			if i == 0 {
				deadline = start
				s.Require().WithinDuration(startedAt.Add(3*time.Second), deadline, 750*time.Millisecond)
			}
			s.Equal(deadline, start)
		case <-ctx.Done():
			s.T().Fatalf("only %d reads started: %v", i, ctx.Err())
		}
	}
	s.Require().Never(func() bool { return len(starts) != 0 }, 30*time.Millisecond, time.Millisecond)
	close(release)
	s.Require().NoError(<-result)
	close(starts)
	reads := concurrency
	for start := range starts {
		reads++
		s.Equal(deadline, start)
	}
	s.Equal(pageSize, reads)
	s.False(exceededLimit.Load())
}

func (s *adminserviceSuite) TestNamespaceFieldPreservationEagerCancelsLookup() {
	ctx, cancel := context.WithTimeout(s.T().Context(), 2*time.Second)
	defer cancel()
	started := make(chan time.Time, 1)
	receiver := &namespaceFieldRPCDescriber{describe: func(ctx context.Context, _ string) (*workflowservice.DescribeNamespaceResponse, error) {
		deadline, _ := ctx.Deadline()
		started <- deadline
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	req := &adminservice.GetNamespaceRequest{Attributes: &adminservice.GetNamespaceRequest_Id{Id: fieldPreservationRPCID}}
	resp := &adminservice.GetNamespaceResponse{
		Info:              fieldPreservationRPCTask(fieldPreservationRPCID).GetNamespaceTaskAttributes().Info,
		IsGlobalNamespace: true,
	}
	original := proto.CloneOf(resp)
	s.adminClientMock.EXPECT().GetNamespace(ctx, req).Return(resp, nil)
	server := s.namespaceFieldPreservationRPCServer(receiver, true)
	result := make(chan error, 1)
	go func() {
		_, err := server.GetNamespace(ctx, req)
		result <- err
	}()
	select {
	case deadline := <-started:
		callerDeadline, _ := ctx.Deadline()
		s.Equal(callerDeadline, deadline)
		cancel()
	case <-time.After(5 * time.Second):
		s.T().Fatal("receiver lookup did not start")
	}
	select {
	case err := <-result:
		s.Equal(codes.Canceled, status.Code(err))
		s.True(proto.Equal(original, resp))
	case <-time.After(5 * time.Second):
		s.T().Fatal("receiver lookup did not stop")
	}
}

func (s *adminserviceSuite) TestNamespaceFieldPreservationEager() {
	const senderName = "orders"
	const canonicalID = "abcdef01-1111-1111-1111-111111111111"
	byID := &adminservice.GetNamespaceRequest{Attributes: &adminservice.GetNamespaceRequest_Id{Id: fieldPreservationRPCID}}
	byUppercaseID := &adminservice.GetNamespaceRequest{Attributes: &adminservice.GetNamespaceRequest_Id{Id: "ABCDEF01-1111-1111-1111-111111111111"}}
	byName := &adminservice.GetNamespaceRequest{Attributes: &adminservice.GetNamespaceRequest_Namespace{Namespace: senderName}}
	for _, tc := range []struct {
		name, reportedID                  string
		req                               *adminservice.GetNamespaceRequest
		configured, global, read          bool
		nilSenderData, missingReceiverKey bool
	}{
		{name: "by UUID", req: byID, configured: true, global: true, read: true},
		{name: "uppercase UUID request reads the returned UUID", req: byUppercaseID, reportedID: canonicalID, configured: true, global: true, read: true},
		{name: "by name with nil sender data", req: byName, configured: true, global: true, read: true, nilSenderData: true},
		{name: "receiver exists without the key", req: byID, configured: true, global: true, read: true, missingReceiverKey: true},
		{name: "local namespace", req: byID, configured: true},
		{name: "unconfigured", req: byName, global: true},
	} {
		s.Run(tc.name, func() {
			reportedID := tc.reportedID
			if reportedID == "" {
				reportedID = fieldPreservationRPCID
			}
			receiver := &namespaceFieldRPCDescriber{describe: func(_ context.Context, id string) (*workflowservice.DescribeNamespaceResponse, error) {
				resp := fieldPreservationRPCReadback(id, "receiver description", "")
				resp.NamespaceInfo.Name = "orders.account"
				if tc.missingReceiverKey {
					resp.NamespaceInfo.Data = nil
				}
				return resp, nil
			}}
			resp := &adminservice.GetNamespaceResponse{
				Info:              fieldPreservationRPCTask(reportedID).GetNamespaceTaskAttributes().Info,
				IsGlobalNamespace: tc.global,
				ConfigVersion:     17,
				FailoverVersion:   31,
				ReplicationConfig: replicationConfig("sender", "sender", "receiver"),
			}
			if tc.nilSenderData {
				resp.Info.Data = nil
			}
			want := proto.CloneOf(resp)
			var wantReads []string
			if tc.read {
				wantReads = []string{reportedID}
				want.Info.Description = "receiver description"
				switch {
				case tc.nilSenderData:
					want.Info.Data = map[string]string{"team.owner": ""}
				case tc.missingReceiverKey:
					delete(want.Info.Data, "team.owner")
				default:
					want.Info.Data["team.owner"] = ""
				}
			}

			ctx := s.T().Context()
			s.adminClientMock.EXPECT().GetNamespace(ctx, tc.req).Return(resp, nil)
			server := s.namespaceFieldPreservationRPCServer(receiver, tc.configured)
			got, err := server.GetNamespace(ctx, tc.req)
			s.Require().NoError(err)
			s.True(proto.Equal(want, got), "response = %v, want %v", got, want)
			s.ElementsMatch(wantReads, receiver.requestedIDs())
		})
	}
}

func (s *adminserviceSuite) TestNamespaceFieldPreservationEagerRejectsMalformedSenderSnapshot() {
	byID := &adminservice.GetNamespaceRequest{Attributes: &adminservice.GetNamespaceRequest_Id{Id: fieldPreservationRPCID}}
	byName := &adminservice.GetNamespaceRequest{Attributes: &adminservice.GetNamespaceRequest_Namespace{Namespace: "orders"}}
	for _, tc := range []struct {
		name string
		req  *adminservice.GetNamespaceRequest
		info *namespacepb.NamespaceInfo
	}{
		{name: "missing info", req: byID},
		{name: "missing UUID in a name response", req: byName, info: &namespacepb.NamespaceInfo{Name: "orders"}},
		{name: "missing UUID in a UUID response", req: byID, info: &namespacepb.NamespaceInfo{Name: "orders"}},
		{name: "UUID differs from request", req: byID, info: &namespacepb.NamespaceInfo{Id: fieldPreservationRPCOtherID, Name: "orders"}},
	} {
		s.Run(tc.name, func() {
			receiver := &namespaceFieldRPCDescriber{}
			resp := &adminservice.GetNamespaceResponse{Info: tc.info, IsGlobalNamespace: true}
			original := proto.CloneOf(resp)

			ctx := s.T().Context()
			s.adminClientMock.EXPECT().GetNamespace(ctx, tc.req).Return(resp, nil)
			server := s.namespaceFieldPreservationRPCServer(receiver, true)
			got, err := server.GetNamespace(ctx, tc.req)
			s.Equal(codes.Unavailable, status.Code(err))
			s.Nil(got)
			s.True(proto.Equal(original, resp), "response changed to %v", resp)
			s.Empty(receiver.requestedIDs())
		})
	}
}

func (s *adminserviceSuite) TestNamespaceFieldPreservationEagerReceiverErrors() {
	for _, tc := range []struct {
		name         string
		receiverResp *workflowservice.DescribeNamespaceResponse
		receiverErr  error
		code         codes.Code
	}{
		{name: "exact typed absence", receiverErr: serviceerror.ToStatus(serviceerror.NewNamespaceNotFound(fieldPreservationRPCID)).Err(), code: codes.OK},
		{name: "typed absence for a different UUID", receiverErr: serviceerror.ToStatus(serviceerror.NewNamespaceNotFound(fieldPreservationRPCOtherID)).Err(), code: codes.Unavailable},
		{name: "bare NotFound mentioning the UUID", receiverErr: status.Error(codes.NotFound, "Namespace "+fieldPreservationRPCID+" is not found."), code: codes.Unavailable},
		{name: "deadline exceeded", receiverErr: status.Error(codes.DeadlineExceeded, "receiver timed out"), code: codes.DeadlineExceeded},
		{name: "nil response", code: codes.Unavailable},
		{name: "missing namespace info", receiverResp: &workflowservice.DescribeNamespaceResponse{}, code: codes.Unavailable},
		{name: "missing namespace UUID", receiverResp: fieldPreservationRPCReadback("", "unknown", "unknown"), code: codes.Unavailable},
		{name: "receiver UUID mismatch", receiverResp: fieldPreservationRPCReadback(fieldPreservationRPCOtherID, "different namespace", "other"), code: codes.Unavailable},
	} {
		s.Run(tc.name, func() {
			receiver := &namespaceFieldRPCDescriber{describe: func(context.Context, string) (*workflowservice.DescribeNamespaceResponse, error) {
				return tc.receiverResp, tc.receiverErr
			}}
			resp := &adminservice.GetNamespaceResponse{
				Info:              fieldPreservationRPCTask(fieldPreservationRPCID).GetNamespaceTaskAttributes().Info,
				IsGlobalNamespace: true,
				ConfigVersion:     17,
			}
			original := proto.CloneOf(resp)

			ctx := s.T().Context()
			req := &adminservice.GetNamespaceRequest{Attributes: &adminservice.GetNamespaceRequest_Id{Id: fieldPreservationRPCID}}
			s.adminClientMock.EXPECT().GetNamespace(ctx, req).Return(resp, nil)
			server := s.namespaceFieldPreservationRPCServer(receiver, true)
			got, err := server.GetNamespace(ctx, req)
			s.Equal(tc.code, status.Code(err))
			s.Equal([]string{fieldPreservationRPCID}, receiver.requestedIDs())
			if tc.code != codes.OK {
				s.ErrorContains(err, fieldPreservationRPCID)
				s.Nil(got)
				s.True(proto.Equal(original, resp), "response changed to %v", resp)
				return
			}
			s.Require().NoError(err)
			original.Info.Description = ""
			delete(original.Info.Data, "team.owner")
			s.True(proto.Equal(original, got), "response = %v, want %v", got, original)
		})
	}
}

type namespaceFieldRPCDescriber struct {
	mu       sync.Mutex
	ids      []string
	describe func(context.Context, string) (*workflowservice.DescribeNamespaceResponse, error)
}

func (d *namespaceFieldRPCDescriber) DescribeNamespace(ctx context.Context, req *workflowservice.DescribeNamespaceRequest, _ ...grpc.CallOption) (*workflowservice.DescribeNamespaceResponse, error) {
	d.mu.Lock()
	d.ids = append(d.ids, req.GetId())
	d.mu.Unlock()
	if req.GetNamespace() != "" || req.GetId() == "" || d.describe == nil {
		return nil, status.Error(codes.InvalidArgument, "unexpected namespace lookup")
	}
	return d.describe(ctx, req.GetId())
}

func (d *namespaceFieldRPCDescriber) requestedIDs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.ids...)
}

func (s *adminserviceSuite) namespaceFieldPreservationRPCServer(receiver namespaceDescriber, configured bool) adminservice.AdminServiceServer {
	var overrides AdminServiceOverrides
	if configured {
		overrides.namespaceFieldPreserver = &namespaceFieldPreserver{
			fields:   config.NamespaceFields{DataKeys: []string{"team.owner"}, Description: true},
			receiver: receiver,
		}
	}
	return s.newAdminServiceProxyServer(adminProxyServerInput{overrides: overrides}, NewReplicationStreamObserver(log.NewTestLogger()))
}

func fieldPreservationRPCTask(id string) *replicationpb.ReplicationTask {
	return fieldPreservationTask(id, &namespacepb.NamespaceInfo{
		Id:          id,
		Name:        "orders",
		Description: "sender description",
		Data:        map[string]string{"team.owner": "sender", "other": "sender data"},
	})
}

func fieldPreservationTask(id string, info *namespacepb.NamespaceInfo) *replicationpb.ReplicationTask {
	return &replicationpb.ReplicationTask{
		TaskType: enumsspb.REPLICATION_TASK_TYPE_NAMESPACE_TASK,
		Attributes: &replicationpb.ReplicationTask_NamespaceTaskAttributes{
			NamespaceTaskAttributes: &replicationpb.NamespaceTaskAttributes{
				Id: id, Info: info, ConfigVersion: 17, FailoverVersion: 31,
				NamespaceOperation: enumsspb.NAMESPACE_OPERATION_UPDATE,
				Config:             &namespacepb.NamespaceConfig{},
				ReplicationConfig:  replicationConfig("sender", "sender", "receiver"),
			},
		},
	}
}

func fieldPreservationRPCPage(tasks ...*replicationpb.ReplicationTask) *adminservice.GetNamespaceReplicationMessagesResponse {
	return &adminservice.GetNamespaceReplicationMessagesResponse{
		Messages: &replicationpb.ReplicationMessages{
			ReplicationTasks:       tasks,
			LastRetrievedMessageId: 42,
			HasMore:                true,
		},
	}
}

func fieldPreservationRPCReadback(id, description, owner string) *workflowservice.DescribeNamespaceResponse {
	return &workflowservice.DescribeNamespaceResponse{NamespaceInfo: &namespacepb.NamespaceInfo{
		Id:          id,
		Name:        "orders",
		Description: description,
		Data:        map[string]string{"team.owner": owner, "other": "receiver data"},
	}}
}
