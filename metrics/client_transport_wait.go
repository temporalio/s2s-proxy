package metrics

import (
	"context"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
)

type clientTransportWaitContextKey struct{}

type transportWaitRecorder interface {
	AddWaiting(direction string, pool string, delta float64)
	Observe(direction string, pool string, grpcType string, service string, method string, outcome string, elapsed time.Duration)
}

type clientTransportWaitState struct {
	direction string
	pool      string
	service   string
	method    string

	mu       sync.Mutex
	started  time.Time
	grpcType string
	waiting  bool
	finished bool
	recorder transportWaitRecorder
	now      func() time.Time
}

// NewClientTransportWaitStatsHandler measures how long a client RPC waits
// before gRPC emits its outbound headers. grpc-go emits Begin before its picker
// runs and OutHeader only after the selected transport admits a new stream, so
// this interval includes resolver, picker, connection, and transport admission
// wait but excludes the upstream response. An RPC that ends first is classified
// separately so transport starvation is distinguishable from a slow upstream.
func NewClientTransportWaitStatsHandler(direction string, pool string) stats.Handler {
	return newClientTransportWaitStatsHandler(direction, pool, prometheusTransportWaitRecorder{}, time.Now)
}

func newClientTransportWaitStatsHandler(
	direction string,
	pool string,
	recorder transportWaitRecorder,
	now func() time.Time,
) stats.Handler {
	if pool == "" {
		pool = "shared"
	}
	return &clientTransportWaitStatsHandler{direction: direction, pool: pool, recorder: recorder, now: now}
}

type clientTransportWaitStatsHandler struct {
	direction string
	pool      string
	recorder  transportWaitRecorder
	now       func() time.Time
}

func (h *clientTransportWaitStatsHandler) TagRPC(ctx context.Context, info *stats.RPCTagInfo) context.Context {
	service, method := splitFullMethod(info.FullMethodName)
	state := &clientTransportWaitState{
		direction: h.direction,
		pool:      h.pool,
		service:   service,
		method:    method,
		recorder:  h.recorder,
		now:       h.now,
	}
	return context.WithValue(ctx, clientTransportWaitContextKey{}, state)
}

func (*clientTransportWaitStatsHandler) HandleRPC(ctx context.Context, rpcStats stats.RPCStats) {
	state, ok := ctx.Value(clientTransportWaitContextKey{}).(*clientTransportWaitState)
	if !ok {
		return
	}

	switch event := rpcStats.(type) {
	case *stats.Begin:
		state.begin(event)
	case *stats.OutHeader:
		state.finish("ready")
	case *stats.End:
		state.finish(outcomeBeforeHeader(event.Error))
	}
}

func (*clientTransportWaitStatsHandler) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}

func (*clientTransportWaitStatsHandler) HandleConn(context.Context, stats.ConnStats) {}

func (s *clientTransportWaitState) begin(event *stats.Begin) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiting || s.finished {
		return
	}
	s.started = s.now()
	s.grpcType = grpcType(event.IsClientStream, event.IsServerStream)
	s.waiting = true
	s.recorder.AddWaiting(s.direction, s.pool, 1)
}

func (s *clientTransportWaitState) finish(outcome string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.waiting || s.finished {
		return
	}
	s.finished = true
	s.waiting = false
	s.recorder.AddWaiting(s.direction, s.pool, -1)
	s.recorder.Observe(
		s.direction,
		s.pool,
		s.grpcType,
		s.service,
		s.method,
		outcome,
		s.now().Sub(s.started),
	)
}

type prometheusTransportWaitRecorder struct{}

func (prometheusTransportWaitRecorder) AddWaiting(direction string, pool string, delta float64) {
	GRPCClientTransportWaiting.WithLabelValues(direction, pool).Add(delta)
}

func (prometheusTransportWaitRecorder) Observe(
	direction string,
	pool string,
	grpcType string,
	service string,
	method string,
	outcome string,
	elapsed time.Duration,
) {
	GRPCClientTimeToOutHeader.WithLabelValues(direction, pool, grpcType, service, method, outcome).Observe(elapsed.Seconds())
}

func splitFullMethod(fullMethod string) (string, string) {
	trimmed := strings.TrimPrefix(fullMethod, "/")
	service, method, found := strings.Cut(trimmed, "/")
	if !found {
		return "unknown", trimmed
	}
	return service, method
}

func grpcType(clientStream, serverStream bool) string {
	switch {
	case clientStream && serverStream:
		return "bidi_stream"
	case clientStream:
		return "client_stream"
	case serverStream:
		return "server_stream"
	default:
		return "unary"
	}
}

func outcomeBeforeHeader(err error) string {
	switch status.Code(err) {
	case codes.DeadlineExceeded:
		return "deadline_exceeded_before_header"
	case codes.Canceled:
		return "canceled_before_header"
	default:
		return "ended_before_header"
	}
}
