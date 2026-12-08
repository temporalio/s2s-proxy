package proxy

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/server/api/adminservice/v1"
	"go.temporal.io/server/common/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/temporalio/s2s-proxy/endtoendtest"
	"github.com/temporalio/s2s-proxy/transport/grpcutil"
)

func TestMultiClientConn(t *testing.T) {
	scenario := endtoendtest.NewYamuxGRPCScenario(t, 10, log.NewTestLogger())
	mcc, err := grpcutil.NewMultiClientConn(t.Context(), "testconn",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultServiceConfig(`{"loadBalancingPolicy":"round_robin"}`),
	)
	require.NoError(t, err)
	connMap := map[string]func() (net.Conn, error){"Mux": scenario.Muxes[0].ClientMux.Open}
	mcc.UpdateState(connMap)
	requireCallWithNewClient(t, mcc)
}

func TestMultiClientWaitsForResolve(t *testing.T) {
	scenario := endtoendtest.NewYamuxGRPCScenario(t, 10, log.NewTestLogger())
	mcc, err := grpcutil.NewMultiClientConn(t.Context(), "testconn",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultServiceConfig(`{"loadBalancingPolicy":"round_robin"}`))
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		// This call will hang until UpdateState!
		requireCallWithNewClient(t, mcc)
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("Call should be blocked on resolver initialization")
	case <-time.After(time.Millisecond * 100):
	}
	connMap := map[string]func() (net.Conn, error){"a mux!": scenario.Muxes[0].ClientMux.Open}
	mcc.UpdateState(connMap)
	select {
	case <-done:
	case <-time.After(time.Millisecond * 100):
		t.Fatal("Should have seen delayed call")
	}
}

func TestMultiClientUpdateState(t *testing.T) {
	scenario := endtoendtest.NewYamuxGRPCScenario(t, 10, log.NewTestLogger())
	mcc, err := grpcutil.NewMultiClientConn(t.Context(), "testconn",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultServiceConfig(`{"loadBalancingPolicy":"round_robin"}`))
	require.NoError(t, err)
	require.False(t, mcc.CanMakeCalls())
	connMap := map[string]func() (net.Conn, error){"a mux!": scenario.Muxes[0].ClientMux.Open}
	mcc.UpdateState(connMap)
	require.True(t, mcc.CanMakeCalls())
	requireCallWithNewClient(t, mcc)
	for i := range 10 {
		key := fmt.Sprintf("mux-%d", i)
		connMap[key] = scenario.Muxes[i].ClientMux.Open
	}
	mcc.UpdateState(connMap)
	require.True(t, mcc.CanMakeCalls())
	for range scenario.Muxes {
		requireCallWithNewClient(t, mcc)
	}
	require.True(t, mcc.CanMakeCalls())
	mcc.UpdateState(make(map[string]func() (net.Conn, error)))
	require.False(t, mcc.CanMakeCalls())
	timeout, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	client := adminservice.NewAdminServiceClient(mcc)
	_, err = client.DescribeCluster(timeout, &adminservice.DescribeClusterRequest{})
	require.Equal(t, status.Code(err), codes.Unavailable)
	cancel()
}

func TestMultiClientUpdateStateAsyncClient(t *testing.T) {
	const (
		requestsPerBatch  = 500
		originalPeer      = "adminService on mux 0"
		firstReplacement  = "adminService on mux 1"
		secondReplacement = "adminService on mux 3"
	)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	scenario := endtoendtest.NewYamuxGRPCScenario(t, 4, log.NewTestLogger())
	t.Cleanup(scenario.Close)
	mcc, err := grpcutil.NewMultiClientConn(ctx, "testconn",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultServiceConfig(`{"loadBalancingPolicy":"round_robin"}`))
	require.NoError(t, err)
	mcc.UpdateState(map[string]func() (net.Conn, error){"mux 0": scenario.Muxes[0].ClientMux.Open})
	client := adminservice.NewAdminServiceClient(mcc)

	describePeer := func() (string, error) {
		response, err := client.DescribeCluster(ctx, &adminservice.DescribeClusterRequest{}, grpc.WaitForReady(true))
		return response.GetClusterName(), err
	}
	type batchResult struct {
		responses map[string]int
		err       error
	}
	collectBatch := func() batchResult {
		responses := make(map[string]int)
		for i := range requestsPerBatch {
			peer, err := describePeer()
			if err != nil {
				return batchResult{err: fmt.Errorf("request %d: %w", i+1, err)}
			}
			responses[peer]++
		}
		return batchResult{responses: responses}
	}

	results := make(chan batchResult, 1)
	topologyUpdated := make(chan struct{})
	go func() {
		results <- collectBatch()
		select {
		case <-ctx.Done():
			return
		case <-topologyUpdated:
		}

		// The two healthy subchannels reach Ready independently. Observe each before measuring distribution.
		ready := make(map[string]bool)
		for !ready[firstReplacement] || !ready[secondReplacement] {
			peer, err := describePeer()
			if err != nil {
				results <- batchResult{err: fmt.Errorf("waiting for replacement peers: %w", err)}
				return
			}
			if peer != firstReplacement && peer != secondReplacement {
				results <- batchResult{err: fmt.Errorf("received a response from unexpected peer %q", peer)}
				return
			}
			ready[peer] = true
		}
		results <- collectBatch()
	}()
	readBatch := func(phase string) map[string]int {
		t.Helper()
		select {
		case result := <-results:
			require.NoError(t, result.err, phase)
			return result.responses
		case <-ctx.Done():
			t.Fatalf("%s: %v", phase, ctx.Err())
			return nil
		}
	}

	require.Equal(t, map[string]int{originalPeer: requestsPerBatch}, readBatch("before topology update"))

	scenario.CloseMux(0)
	scenario.CloseMux(2)
	mcc.UpdateState(map[string]func() (net.Conn, error){
		"mux 1": scenario.Muxes[1].ClientMux.Open,
		"mux 2": scenario.Muxes[2].ClientMux.Open,
		"mux 3": scenario.Muxes[3].ClientMux.Open,
	})
	close(topologyUpdated)

	responses := readBatch("after topology update")
	require.Greater(t, responses[firstReplacement], 240, responses)
	require.Greater(t, responses[secondReplacement], 240, responses)
	require.Equal(t, requestsPerBatch, responses[firstReplacement]+responses[secondReplacement], responses)
}

func TestMultiClientWithFailedMuxesAndAsyncUpdates(t *testing.T) {
	scenario := endtoendtest.NewYamuxGRPCScenario(t, 10, log.NewTestLogger())
	mcc, err := grpcutil.NewMultiClientConn(t.Context(), "testconn",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultServiceConfig(`{"loadBalancingPolicy":"round_robin"}`))
	require.NoError(t, err)
	mcc.UpdateState(map[string]func() (net.Conn, error){
		"mux 0": scenario.Muxes[0].ClientMux.Open,
		"mux 1": scenario.Muxes[1].ClientMux.Open,
		"mux 2": scenario.Muxes[2].ClientMux.Open,
		"mux 3": scenario.Muxes[3].ClientMux.Open,
	})
	client := adminservice.NewAdminServiceClient(mcc)
	shutdownCh := make(chan struct{})
	clientExited := make(chan struct{}, 1)
	successCh := make(chan struct{}, 100)
	errorCh := make(chan error, 100)
	go func() {
		for {
			_, err := client.DescribeCluster(context.Background(), &adminservice.DescribeClusterRequest{})
			if err != nil {
				errorCh <- err
			} else {
				successCh <- struct{}{}
			}
			select {
			case <-shutdownCh:
				clientExited <- struct{}{}
				return
			default:
			}
		}
	}()
	var successes, errors int
	// Close 3 out of 4 muxes. We should still see successful requests after each close.
	for i := range 3 {
		t.Log("Closing mux", i)
		scenario.CloseMux(i)
		for range 1000 {
			select {
			case <-successCh:
				successes++
			case err = <-errorCh:
				errors++
				t.Log("Unexpected error:", err)
			}
		}
	}
	// Don't close the last mux, we'll throw errors
	//scenario.CloseMux(3)
	shutdownCh <- struct{}{}
	<-clientExited
drainLoop:
	for {
		select {
		case err = <-errorCh:
			errors++
			t.Log("Unexpected error:", err)
		case <-successCh:
			successes++
		default:
			break drainLoop
		}
	}
	t.Log("Successes:", successes, "Errors:", errors)
	require.True(t, errors < 3, "A single error can happen per mux close, if the conn is actively transferring data")
	require.True(t, successes > 300, "Should have reported at least 300 successes")
}

func requireCallWithNewClient(t *testing.T, mcc *grpcutil.MultiClientConn) {
	client := adminservice.NewAdminServiceClient(mcc)
	resp, err := client.DescribeCluster(context.Background(), &adminservice.DescribeClusterRequest{})
	require.NoError(t, err)
	t.Log("Connected to cluster", resp.ClusterName)
}
