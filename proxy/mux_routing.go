package proxy

import (
	"go.temporal.io/server/api/adminservice/v1"

	"github.com/temporalio/s2s-proxy/metrics"
	"github.com/temporalio/s2s-proxy/transport/grpcutil"
)

func isReplicationMuxMethod(fullMethodName string) bool {
	switch fullMethodName {
	case adminservice.AdminService_StreamWorkflowReplicationMessages_FullMethodName,
		adminservice.AdminService_GetReplicationMessages_FullMethodName,
		adminservice.AdminService_GetNamespaceReplicationMessages_FullMethodName,
		adminservice.AdminService_GetDLQReplicationMessages_FullMethodName,
		adminservice.AdminService_ResendReplicationTasks_FullMethodName,
		adminservice.AdminService_GenerateLastHistoryReplicationTasks_FullMethodName,
		adminservice.AdminService_SyncWorkflowState_FullMethodName,
		adminservice.AdminService_ReapplyEvents_FullMethodName:
		return true
	default:
		return false
	}
}

func newMuxPoolObserver(name string, direction string) func(grpcutil.MuxPoolSnapshot) {
	return func(snapshot grpcutil.MuxPoolSnapshot) {
		observeMuxPool(name, direction, grpcutil.MuxPoolGeneral, snapshot.General)
		observeMuxPool(name, direction, grpcutil.MuxPoolReplication, snapshot.Replication)
	}
}

func observeMuxPool(name string, direction string, pool grpcutil.MuxPool, status grpcutil.MuxPoolStatus) {
	labels := []string{name, direction, string(pool)}
	metrics.MuxPoolSessionsTarget.WithLabelValues(labels...).Set(float64(status.Target))
	metrics.MuxPoolSessionsAssigned.WithLabelValues(labels...).Set(float64(status.Assigned))
}
