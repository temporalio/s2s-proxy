package mux

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/server/api/adminservice/v1"
	"go.temporal.io/server/common/log"
	"google.golang.org/grpc"

	"github.com/temporalio/s2s-proxy/config"
	"github.com/temporalio/s2s-proxy/endtoendtest/testservices"
	"github.com/temporalio/s2s-proxy/metrics"
	"github.com/temporalio/s2s-proxy/transport/grpcutil"
)

func init() {
	MuxManagerStartDelay = 0
}

func TestGRPCMux(t *testing.T) {
	logger := log.NewNoopLogger()
	startPeer := func(name string, settings config.ClusterDefinition) (*grpcutil.MultiClientConn, MultiMuxManager) {
		t.Helper()
		client, err := grpcutil.NewMultiClientConn(t.Context(), name, grpcutil.MakeDialOptions(nil, metrics.GRPCOutboundClientMetrics)...)
		require.NoError(t, err)
		server := grpc.NewServer()
		t.Cleanup(server.Stop)
		adminservice.RegisterAdminServiceServer(server, &testservices.EchoAdminService{ServiceName: name, Logger: logger})
		manager, err := NewGRPCMuxManager(t.Context(), name, settings, client, server, logger)
		require.NoError(t, err)
		manager.Start()
		return client, manager
	}

	receiver, listener := startPeer("receiver", config.ClusterDefinition{
		ConnectionType: config.ConnTypeMuxServer,
		MuxAddressInfo: config.TCPTLSInfo{ConnectionString: "127.0.0.1:0"},
		MuxCount:       1,
	})
	require.False(t, receiver.CanMakeCalls(), "receiver has no mux session before the dialer starts")

	dialer, _ := startPeer("dialer", config.ClusterDefinition{
		ConnectionType: config.ConnTypeMuxClient,
		MuxAddressInfo: config.TCPTLSInfo{ConnectionString: listener.Address()},
		MuxCount:       1,
	})
	for _, test := range []struct {
		name string
		from *grpcutil.MultiClientConn
		want string
	}{
		{name: "receiver to dialer", from: receiver, want: "dialer"},
		{name: "dialer to receiver", from: dialer, want: "receiver"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			client := adminservice.NewAdminServiceClient(test.from)
			result, err := client.DescribeCluster(ctx, &adminservice.DescribeClusterRequest{}, grpc.WaitForReady(true))
			require.NoError(t, err)
			require.Equal(t, test.want, result.GetClusterName())
		})
	}
}
