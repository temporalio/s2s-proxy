package metrics

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
)

func TestClientTransportWaitStatsHandler(t *testing.T) {
	start := time.Date(2026, time.November, 30, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name        string
		pool        string
		method      string
		begin       stats.Begin
		endErr      error
		outHeader   bool
		wantPool    string
		wantType    string
		wantService string
		wantMethod  string
		wantOutcome string
	}{
		{name: "unary becomes ready", pool: "general", method: "/temporal.api.workflowservice.v1.WorkflowService/DescribeWorkflowExecution", outHeader: true, wantPool: "general", wantType: "unary", wantService: "temporal.api.workflowservice.v1.WorkflowService", wantMethod: "DescribeWorkflowExecution", wantOutcome: "ready"},
		{name: "client stream exceeds deadline", pool: "replication", method: "/temporal.api.adminservice.v1.AdminService/GetReplicationMessages", begin: stats.Begin{IsClientStream: true}, endErr: status.Error(codes.DeadlineExceeded, "deadline"), wantPool: "replication", wantType: "client_stream", wantService: "temporal.api.adminservice.v1.AdminService", wantMethod: "GetReplicationMessages", wantOutcome: "deadline_exceeded_before_header"},
		{name: "server stream is canceled", method: "/temporal.api.adminservice.v1.AdminService/StreamWorkflowReplicationMessages", begin: stats.Begin{IsServerStream: true}, endErr: status.Error(codes.Canceled, "canceled"), wantPool: "shared", wantType: "server_stream", wantService: "temporal.api.adminservice.v1.AdminService", wantMethod: "StreamWorkflowReplicationMessages", wantOutcome: "canceled_before_header"},
		{name: "bidi stream ends before headers", pool: "replication", method: "Malformed", begin: stats.Begin{IsClientStream: true, IsServerStream: true}, wantPool: "replication", wantType: "bidi_stream", wantService: "unknown", wantMethod: "Malformed", wantOutcome: "ended_before_header"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := &fakeTransportWaitRecorder{}
			times := []time.Time{start, start.Add(250 * time.Millisecond)}
			handler := newClientTransportWaitStatsHandler("outbound", tt.pool, recorder, func() time.Time {
				value := times[0]
				times = times[1:]
				return value
			})
			ctx := handler.TagRPC(context.Background(), &stats.RPCTagInfo{FullMethodName: tt.method})

			handler.HandleRPC(ctx, &tt.begin)
			handler.HandleRPC(ctx, &tt.begin)
			if tt.outHeader {
				handler.HandleRPC(ctx, &stats.OutHeader{})
				handler.HandleRPC(ctx, &stats.End{})
			} else {
				handler.HandleRPC(ctx, &stats.End{Error: tt.endErr})
				handler.HandleRPC(ctx, &stats.OutHeader{})
			}

			require.Equal(t, []float64{1, -1}, recorder.waitingDeltas)
			require.Equal(t, []transportWaitObservation{{
				direction: "outbound", pool: tt.wantPool, grpcType: tt.wantType,
				service: tt.wantService, method: tt.wantMethod, outcome: tt.wantOutcome,
				elapsed: 250 * time.Millisecond,
			}}, recorder.observations)
		})
	}
}

func TestSplitFullMethod(t *testing.T) {
	for _, tt := range []struct {
		name        string
		fullMethod  string
		wantService string
		wantMethod  string
	}{
		{name: "canonical", fullMethod: "/package.Service/Method", wantService: "package.Service", wantMethod: "Method"},
		{name: "without leading slash", fullMethod: "package.Service/Method", wantService: "package.Service", wantMethod: "Method"},
		{name: "malformed", fullMethod: "Malformed", wantService: "unknown", wantMethod: "Malformed"},
		{name: "empty", wantService: "unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			service, method := splitFullMethod(tt.fullMethod)
			require.Equal(t, tt.wantService, service)
			require.Equal(t, tt.wantMethod, method)
		})
	}
}

type fakeTransportWaitRecorder struct {
	waitingDeltas []float64
	observations  []transportWaitObservation
}

func (r *fakeTransportWaitRecorder) AddWaiting(_ string, _ string, delta float64) {
	r.waitingDeltas = append(r.waitingDeltas, delta)
}

func (r *fakeTransportWaitRecorder) Observe(
	direction string,
	pool string,
	grpcType string,
	service string,
	method string,
	outcome string,
	elapsed time.Duration,
) {
	r.observations = append(r.observations, transportWaitObservation{
		direction: direction, pool: pool, grpcType: grpcType, service: service,
		method: method, outcome: outcome, elapsed: elapsed,
	})
}

type transportWaitObservation struct {
	direction string
	pool      string
	grpcType  string
	service   string
	method    string
	outcome   string
	elapsed   time.Duration
}
