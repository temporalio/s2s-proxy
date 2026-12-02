package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/failure/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/proxy/pkg/codec"
	"go.temporal.io/proxy/pkg/crypto"
	"go.temporal.io/server/api/adminservice/v1"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/persistence/serialization"
	"go.temporal.io/server/common/primitives"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/temporalio/s2s-proxy/interceptor"
	"github.com/temporalio/s2s-proxy/metrics"
)

// fakeRunDescriber answers GetWorkflowExecutionRawHistoryV2 with resp or err
// and records the requests.
type fakeRunDescriber struct {
	mu    sync.Mutex
	resp  *adminservice.GetWorkflowExecutionRawHistoryV2Response
	err   error
	asked []*adminservice.GetWorkflowExecutionRawHistoryV2Request
	// gate, when set, holds every call until it is closed.
	gate chan struct{}
	// entered, when set, gets a value as each call arrives.
	entered         chan struct{}
	waitForDeadline bool
}

func (f *fakeRunDescriber) GetWorkflowExecutionRawHistoryV2(ctx context.Context, req *adminservice.GetWorkflowExecutionRawHistoryV2Request, _ ...grpc.CallOption) (*adminservice.GetWorkflowExecutionRawHistoryV2Response, error) {
	if f.entered != nil {
		f.entered <- struct{}{}
	}
	if f.gate != nil {
		<-f.gate
	}
	if f.waitForDeadline {
		<-ctx.Done()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, req)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return f.resp, f.err
}

func (f *fakeRunDescriber) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.asked)
}

type fakeRunObserver struct {
	mu       sync.Mutex
	notFound []string
}

func (o *fakeRunObserver) SystemPassed(string)                     {}
func (o *fakeRunObserver) SystemSealed(string, string)             {}
func (o *fakeRunObserver) ClassifyFailed(string, error)            {}
func (o *fakeRunObserver) NestedOpenSkipped(string, string, error) {}
func (o *fakeRunObserver) RunNotFound(ns string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.notFound = append(o.notFound, ns)
}

func newTestRunKinds(nsNames map[string]string, d *fakeRunDescriber, obs interceptor.RunObserver) *runKinds {
	return newRunKinds(newNamespaceNames(&fakeDescriber{names: nsNames}), d, nil, 100, obs)
}

func TestSystemRunTemporalSystemNamespace(t *testing.T) {
	d := &fakeRunDescriber{}
	k := newTestRunKinds(map[string]string{"sys-id": "temporal-system"}, d, &fakeRunObserver{})

	ok, err := k.SystemRun(t.Context(), interceptor.RunRef{NamespaceID: "sys-id", WorkflowID: "w", RunID: "r"}, true)
	require.NoError(t, err)
	require.True(t, ok)
	require.Zero(t, d.calls())
}

func TestSystemRunFromCarriedTaskQueue(t *testing.T) {
	for tq, want := range map[string]bool{
		"temporal-sys-per-ns-tq":                   true,
		"temporal-sys-worker-controller-per-ns-tq": true,
		"orders": false,
	} {
		d := &fakeRunDescriber{}
		k := newTestRunKinds(map[string]string{"id": "ns"}, d, &fakeRunObserver{})

		ok, err := k.SystemRun(t.Context(), interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r", TaskQueue: tq}, true)
		require.NoError(t, err, tq)
		require.Equal(t, want, ok, tq)
		require.Zero(t, d.calls(), tq)
	}
}

// historyResp is the first page of a run's raw history: one batch whose
// events are events.
func historyResp(t *testing.T, events ...*history.HistoryEvent) *adminservice.GetWorkflowExecutionRawHistoryV2Response {
	t.Helper()
	blob, err := serialization.NewSerializer().SerializeEvents(events)
	require.NoError(t, err)

	return &adminservice.GetWorkflowExecutionRawHistoryV2Response{HistoryBatches: []*common.DataBlob{blob}}
}

// startedEvent is a run's first event, started of type typ on task queue tq.
func startedEvent(typ, tq string) *history.HistoryEvent {
	return &history.HistoryEvent{
		EventId:   1,
		EventType: enums.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
		Attributes: &history.HistoryEvent_WorkflowExecutionStartedEventAttributes{
			WorkflowExecutionStartedEventAttributes: &history.WorkflowExecutionStartedEventAttributes{
				WorkflowType: &common.WorkflowType{Name: typ},
				TaskQueue:    &taskqueue.TaskQueue{Name: tq},
			},
		},
	}
}

// describeResp is the history of a run started on task queue tq.
func describeResp(t *testing.T, tq string) *adminservice.GetWorkflowExecutionRawHistoryV2Response {
	return historyResp(t, startedEvent("wf", tq))
}

func TestSystemRunLooksUp(t *testing.T) {
	d := &fakeRunDescriber{resp: describeResp(t, "temporal-sys-per-ns-tq")}
	k := newTestRunKinds(map[string]string{"id": "ns"}, d, &fakeRunObserver{})

	ok, err := k.SystemRun(t.Context(), interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}, true)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 1, d.calls())
	require.Equal(t, "id", d.asked[0].GetNamespaceId())
	require.Equal(t, "w", d.asked[0].GetExecution().GetWorkflowId())
	require.Equal(t, "r", d.asked[0].GetExecution().GetRunId())
	require.Equal(t, int32(1), d.asked[0].GetMaximumPageSize(), "only the first batch is needed")
}

func TestSystemRunIgnoresTypeAndID(t *testing.T) {
	d := &fakeRunDescriber{resp: historyResp(t, startedEvent("temporal-sys-scheduler-workflow", "orders"))}
	k := newTestRunKinds(map[string]string{"id": "ns"}, d, &fakeRunObserver{})

	ok, err := k.SystemRun(t.Context(), interceptor.RunRef{NamespaceID: "id", WorkflowID: "temporal-sys-scheduler:x", RunID: "r"}, true)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestSystemRunHistoryWithoutStartIsAnError(t *testing.T) {
	for name, resp := range map[string]*adminservice.GetWorkflowExecutionRawHistoryV2Response{
		"no batches":                  {},
		"started event without queue": describeResp(t, ""),
		"first event is not the start": historyResp(t, &history.HistoryEvent{
			EventId:   2,
			EventType: enums.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
		}),
		"undecodable batch": {HistoryBatches: []*common.DataBlob{{
			EncodingType: enums.ENCODING_TYPE_PROTO3,
			Data:         []byte("not events"),
		}}},
	} {
		d := &fakeRunDescriber{resp: resp}
		k := newTestRunKinds(map[string]string{"id": "ns"}, d, &fakeRunObserver{})

		_, err := k.SystemRun(t.Context(), interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}, true)
		require.Error(t, err, name)
	}
}

func TestSystemRunEmptyRefIsNotSystem(t *testing.T) {
	d := &fakeRunDescriber{}
	k := newTestRunKinds(map[string]string{"id": "ns"}, d, &fakeRunObserver{})

	ok, err := k.SystemRun(t.Context(), interceptor.RunRef{NamespaceID: "id"}, true)
	require.NoError(t, err)
	require.False(t, ok)
	require.Zero(t, d.calls())
}

func TestSystemRunNotFound(t *testing.T) {
	d := &fakeRunDescriber{err: serviceerror.NewNotFound("no such run")}
	obs := &fakeRunObserver{}
	k := newTestRunKinds(map[string]string{"id": "ns"}, d, obs)
	ref := interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}

	for range 2 {
		ok, err := k.SystemRun(t.Context(), ref, true)
		require.NoError(t, err)
		require.False(t, ok)
	}

	// A run missing here now may be replicated in later, after a failback,
	// and must then be classified for what it is.
	require.Equal(t, 2, d.calls(), "NotFound is not cached")
	require.Equal(t, []string{"id", "id"}, obs.notFound, "observed on every lookup, by namespace ID")
}

func TestSystemRunSenderLookupOnlyClassifiesOpening(t *testing.T) {
	local := &fakeRunDescriber{err: wireErr(serviceerror.NewNotFound("not applied locally"))}
	sender := &fakeRunDescriber{resp: describeResp(t, "temporal-sys-per-ns-tq")}
	names := newNamespaceNames(&fakeDescriber{names: map[string]string{"id": "ns"}})
	k := newRunKinds(names, local, sender, 100, &fakeRunObserver{})
	ref := interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}

	for range 2 {
		system, err := k.SystemRun(t.Context(), ref, false)
		require.NoError(t, err)
		require.True(t, system)
	}
	require.Equal(t, 1, local.calls())
	require.Equal(t, 1, sender.calls(), "the sender answer was cached for opening")
	require.True(t, proto.Equal(local.asked[0], sender.asked[0]))
	require.Equal(t, "r", sender.asked[0].GetExecution().GetRunId())
	require.Equal(t, int32(1), sender.asked[0].GetMaximumPageSize())

	system, err := k.SystemRun(t.Context(), ref, true)
	require.NoError(t, err)
	require.False(t, system, "the sender cannot influence sealing")
	require.Equal(t, 2, local.calls())
	require.Equal(t, 1, sender.calls(), "sealing only consulted local history")
}

func TestSystemRunSenderLookupHasItsOwnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		local := &fakeRunDescriber{waitForDeadline: true}
		sender := &fakeRunDescriber{resp: describeResp(t, "temporal-sys-per-ns-tq")}
		names := newNamespaceNames(&fakeDescriber{names: map[string]string{"id": "ns"}})
		k := newRunKinds(names, local, sender, 100, &fakeRunObserver{})
		ref := interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}

		start := time.Now()
		system, err := k.SystemRun(t.Context(), ref, false)
		require.NoError(t, err)
		require.True(t, system)
		require.Equal(t, localOpenLookupTimeout, time.Since(start))
		require.Equal(t, 1, local.calls())
		require.Equal(t, 1, sender.calls())
	})
}

func TestSystemRunSenderNotFoundAfterLocalFailureReturnsError(t *testing.T) {
	localErr := status.Error(codes.DeadlineExceeded, "waiting for workflow lock")
	senderErr := wireErr(serviceerror.NewNotFound("not on the sender"))
	local := &fakeRunDescriber{err: localErr}
	sender := &fakeRunDescriber{err: senderErr}
	names := newNamespaceNames(&fakeDescriber{names: map[string]string{"id": "ns"}})
	k := newRunKinds(names, local, sender, 100, &fakeRunObserver{})
	ref := interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}

	_, err := k.SystemRun(t.Context(), ref, false)
	require.ErrorIs(t, err, localErr)
	require.ErrorIs(t, err, senderErr)
	require.Equal(t, 1, sender.calls())
}

func TestSystemRunMissingOnBothClustersIsNotCached(t *testing.T) {
	local := &fakeRunDescriber{err: wireErr(serviceerror.NewNotFound("not applied locally"))}
	sender := &fakeRunDescriber{err: wireErr(serviceerror.NewNotFound("not on the sender"))}
	names := newNamespaceNames(&fakeDescriber{names: map[string]string{"id": "ns"}})
	k := newRunKinds(names, local, sender, 100, &fakeRunObserver{})
	ref := interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}

	system, err := k.SystemRun(t.Context(), ref, false)
	require.NoError(t, err)
	require.False(t, system)

	sender.err, sender.resp = nil, describeResp(t, "temporal-sys-per-ns-tq")
	system, err = k.SystemRun(t.Context(), ref, false)
	require.NoError(t, err)
	require.True(t, system)
	require.Equal(t, 2, sender.calls(), "missing history did not cache a customer-run classification")
}

func TestSystemRunSenderLookupFailureIsNotCached(t *testing.T) {
	local := &fakeRunDescriber{err: wireErr(serviceerror.NewNotFound("not applied locally"))}
	sender := &fakeRunDescriber{err: status.Error(codes.PermissionDenied, "cannot read sender history")}
	names := newNamespaceNames(&fakeDescriber{names: map[string]string{"id": "ns"}})
	k := newRunKinds(names, local, sender, 100, &fakeRunObserver{})
	ref := interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}

	_, err := k.SystemRun(t.Context(), ref, false)
	require.ErrorContains(t, err, "failed to read sender history")
	require.Equal(t, codes.PermissionDenied, status.Code(err))

	sender.err, sender.resp = nil, describeResp(t, "orders")
	system, err := k.SystemRun(t.Context(), ref, false)
	require.NoError(t, err)
	require.False(t, system)
	require.Equal(t, 2, sender.calls())
}

func TestSystemRunLookupError(t *testing.T) {
	for _, lookupErr := range []error{
		context.DeadlineExceeded,
		status.Error(codes.PermissionDenied, "no"),
	} {
		d := &fakeRunDescriber{err: lookupErr}
		k := newTestRunKinds(map[string]string{"id": "ns"}, d, &fakeRunObserver{})
		ref := interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}

		_, err := k.SystemRun(t.Context(), ref, true)
		require.ErrorIs(t, err, lookupErr)

		d.err, d.resp = nil, describeResp(t, "temporal-sys-per-ns-tq")
		ok, err := k.SystemRun(t.Context(), ref, true)
		require.NoError(t, err, "the failure was not cached")
		require.True(t, ok)
		require.Equal(t, 2, d.calls())
	}
}

func TestSystemRunGRPCNotFound(t *testing.T) {
	d := &fakeRunDescriber{err: status.Error(codes.NotFound, "gone")}
	k := newTestRunKinds(map[string]string{"id": "ns"}, d, &fakeRunObserver{})

	ok, err := k.SystemRun(t.Context(), interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}, true)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestSystemRunUnresolvedNamespace(t *testing.T) {
	d := &fakeRunDescriber{}
	k := newTestRunKinds(map[string]string{}, d, &fakeRunObserver{})
	k.names = newNamespaceNames(&fakeDescriber{err: errors.New("unknown")})

	_, err := k.SystemRun(t.Context(), interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}, true)
	require.ErrorContains(t, err, "unknown")
	require.Zero(t, d.calls())
}

func TestSystemRunCachesAndShares(t *testing.T) {
	const callers = 50

	d := &fakeRunDescriber{resp: describeResp(t, "temporal-sys-per-ns-tq"), gate: make(chan struct{}), entered: make(chan struct{}, callers)}
	k := newTestRunKinds(map[string]string{"id": "ns"}, d, &fakeRunObserver{})
	ref := interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}

	var (
		wg      sync.WaitGroup
		started atomic.Int32
		results [callers]bool
		errs    [callers]error
	)
	for i := range callers {
		wg.Go(func() {
			started.Add(1)
			results[i], errs[i] = k.SystemRun(t.Context(), ref, true)
		})
	}
	// Hold the lookup until it is in flight and every caller has started. A
	// caller may not have reached the singleflight yet, so this does not prove
	// all 50 are waiting on it; the single describe below holds regardless,
	// since a flight finishing early leaves its answer in the cache.
	<-d.entered
	require.Eventually(t, func() bool { return started.Load() == callers }, 5*time.Second, time.Millisecond)
	close(d.gate)
	wg.Wait()

	for i := range callers {
		require.NoError(t, errs[i])
		require.True(t, results[i])
	}
	require.Equal(t, 1, d.calls(), "concurrent callers share one lookup")

	ok, err := k.SystemRun(t.Context(), ref, true)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 1, d.calls(), "a later call hits the cache")
}

// perRunDescriber answers by workflow ID, so runs can differ.
type perRunDescriber struct {
	t  *testing.T
	tq map[string]string
}

func (p perRunDescriber) GetWorkflowExecutionRawHistoryV2(_ context.Context, req *adminservice.GetWorkflowExecutionRawHistoryV2Request, _ ...grpc.CallOption) (*adminservice.GetWorkflowExecutionRawHistoryV2Response, error) {
	return describeResp(p.t, p.tq[req.GetExecution().GetWorkflowId()+"|"+req.GetExecution().GetRunId()]), nil
}

func TestSystemRunKeysDoNotCollide(t *testing.T) {
	d := perRunDescriber{t: t, tq: map[string]string{
		"a/b|c": "temporal-sys-per-ns-tq",
		"a|b/c": "orders",
	}}
	k := newRunKinds(newNamespaceNames(&fakeDescriber{names: map[string]string{"id": "ns"}}), d, nil, 100, &fakeRunObserver{})

	ok, err := k.SystemRun(t.Context(), interceptor.RunRef{NamespaceID: "id", WorkflowID: "a/b", RunID: "c"}, true)
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = k.SystemRun(t.Context(), interceptor.RunRef{NamespaceID: "id", WorkflowID: "a", RunID: "b/c"}, true)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestSystemRunPartialRefIsNotSystem(t *testing.T) {
	for _, ref := range []interceptor.RunRef{
		{NamespaceID: "id", WorkflowID: "w"},
		{NamespaceID: "id", RunID: "r"},
	} {
		d := &fakeRunDescriber{resp: describeResp(t, "temporal-sys-per-ns-tq")}
		k := newTestRunKinds(map[string]string{"id": "ns"}, d, &fakeRunObserver{})

		ok, err := k.SystemRun(t.Context(), ref, true)
		require.NoError(t, err)
		require.False(t, ok)
		require.Zero(t, d.calls())
	}
}

// wireErr is err as a gRPC server would send it.
func wireErr(err error) error {
	return serviceerror.ToStatus(err).Err()
}

func TestSystemRunNamespaceNotFoundIsAnError(t *testing.T) {
	// The wire form: a raw gRPC status with code NotFound and NamespaceNotFound
	// details, as it arrives with no client interceptor converting it.
	d := &fakeRunDescriber{err: wireErr(serviceerror.NewNamespaceNotFound("ns"))}
	obs := &fakeRunObserver{}
	k := newTestRunKinds(map[string]string{"id": "ns"}, d, obs)

	_, err := k.SystemRun(t.Context(), interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}, true)
	require.Error(t, err)
	require.Empty(t, obs.notFound)
}

func TestSystemRunWireNotFound(t *testing.T) {
	d := &fakeRunDescriber{err: wireErr(serviceerror.NewNotFound("x"))}
	obs := &fakeRunObserver{}
	k := newTestRunKinds(map[string]string{"id": "ns"}, d, obs)

	ok, err := k.SystemRun(t.Context(), interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}, true)
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, []string{"id"}, obs.notFound, "counted by namespace ID, like a missing namespace")
}

// unresolvableRunKinds has a namespace resolver that fails every lookup, and
// returns it with the resolver, to show a classification did not need it.
func unresolvableRunKinds(d *fakeRunDescriber) (*runKinds, *fakeDescriber) {
	ns := &fakeDescriber{err: errors.New("namespace lookup must not happen")}

	return newRunKinds(newNamespaceNames(ns), d, nil, 100, &fakeRunObserver{}), ns
}

func TestSystemRunCarriedTaskQueueNeedsNoResolution(t *testing.T) {
	for tq, want := range map[string]bool{"orders": false, "temporal-sys-per-ns-tq": true} {
		d := &fakeRunDescriber{}
		k, ns := unresolvableRunKinds(d)

		ok, err := k.SystemRun(t.Context(), interceptor.RunRef{NamespaceID: "unknown", WorkflowID: "w", RunID: "r", TaskQueue: tq}, true)
		require.NoError(t, err, tq)
		require.Equal(t, want, ok, tq)
		require.Empty(t, ns.asked, tq)
		require.Zero(t, d.calls(), tq)
	}
}

func TestSystemRunEmptyAndPartialRefsNeedNoResolution(t *testing.T) {
	for _, ref := range []interceptor.RunRef{
		{},
		{NamespaceID: "unknown"},
		{NamespaceID: "unknown", WorkflowID: "w"},
		{NamespaceID: "unknown", RunID: "r"},
	} {
		d := &fakeRunDescriber{}
		k, ns := unresolvableRunKinds(d)

		ok, err := k.SystemRun(t.Context(), ref, true)
		require.NoError(t, err, "%+v", ref)
		require.False(t, ok, "%+v", ref)
		require.Empty(t, ns.asked, "%+v", ref)
		require.Zero(t, d.calls(), "%+v", ref)
	}
}

func TestSystemRunSystemNamespaceIDNeedsNoResolution(t *testing.T) {
	d := &fakeRunDescriber{}
	k, ns := unresolvableRunKinds(d)

	ok, err := k.SystemRun(t.Context(), interceptor.RunRef{NamespaceID: primitives.SystemNamespaceID}, true)
	require.NoError(t, err)
	require.True(t, ok)
	require.Empty(t, ns.asked)
	require.Zero(t, d.calls())
}

func TestSystemRunMissingNamespaceIsNotASystemRun(t *testing.T) {
	for name, nsErr := range map[string]error{
		"namespace not found, wire form": wireErr(serviceerror.NewNamespaceNotFound("ns")),
		"not found, wire form":           wireErr(serviceerror.NewNotFound("ns")),
		"namespace not found":            serviceerror.NewNamespaceNotFound("ns"),
	} {
		d := &fakeRunDescriber{}
		obs := &fakeRunObserver{}
		k := newRunKinds(newNamespaceNames(&fakeDescriber{err: nsErr}), d, nil, 100, obs)
		ref := interceptor.RunRef{NamespaceID: "gone", WorkflowID: "w", RunID: "r"}

		for range 2 {
			ok, err := k.SystemRun(t.Context(), ref, true)
			require.NoError(t, err, name)
			require.False(t, ok, name)
		}

		require.Zero(t, d.calls(), name)
		require.Equal(t, []string{"gone", "gone"}, obs.notFound, "%s: observed every time, with the ID, never cached", name)
	}
}

func TestSystemRunNamespaceResolutionFailureIsAnError(t *testing.T) {
	d := &fakeRunDescriber{}
	obs := &fakeRunObserver{}
	k := newRunKinds(newNamespaceNames(&fakeDescriber{err: context.DeadlineExceeded}), d, nil, 100, obs)

	_, err := k.SystemRun(t.Context(), interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}, true)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Empty(t, obs.notFound)
}

func TestRunObserverCounts(t *testing.T) {
	var obs interceptor.RunObserver = newRunObserver(log.NewNoopLogger())

	passed := testutil.ToFloat64(metrics.EncryptionSystemPassed.WithLabelValues("obs-ns"))
	sealed := testutil.ToFloat64(metrics.EncryptionSystemSealed.WithLabelValues("obs-ns", "unlisted_type"))
	missing := testutil.ToFloat64(metrics.EncryptionRunNotFound.WithLabelValues("obs-ns"))
	failed := testutil.ToFloat64(metrics.EncryptionRunClassifyFailures.WithLabelValues("obs-ns"))
	skipped := testutil.ToFloat64(metrics.EncryptionNestedOpenSkipped.WithLabelValues("decode_failed"))

	obs.SystemPassed("obs-ns")
	obs.SystemSealed("obs-ns", "unlisted_type")
	obs.RunNotFound("obs-ns")
	obs.ClassifyFailed("obs-ns", errors.New("boom"))
	obs.NestedOpenSkipped("obs-ns", "decode_failed", errors.New("newer"))

	require.Equal(t, passed+1, testutil.ToFloat64(metrics.EncryptionSystemPassed.WithLabelValues("obs-ns")))
	require.Equal(t, sealed+1, testutil.ToFloat64(metrics.EncryptionSystemSealed.WithLabelValues("obs-ns", "unlisted_type")))
	require.Equal(t, missing+1, testutil.ToFloat64(metrics.EncryptionRunNotFound.WithLabelValues("obs-ns")))
	require.Equal(t, failed+1, testutil.ToFloat64(metrics.EncryptionRunClassifyFailures.WithLabelValues("obs-ns")))
	require.Equal(t, skipped+1, testutil.ToFloat64(metrics.EncryptionNestedOpenSkipped.WithLabelValues("decode_failed")))
}

// An answer decided from a carried task queue is remembered for the run, so
// its later tasks, which carry no queue, need no lookup.
func TestSystemRunCachesCarriedTaskQueue(t *testing.T) {
	for tq, want := range map[string]bool{"orders": false, "temporal-sys-per-ns-tq": true} {
		d := &fakeRunDescriber{}
		k, ns := unresolvableRunKinds(d)
		ref := interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}

		withQueue := ref
		withQueue.TaskQueue = tq
		ok, err := k.SystemRun(t.Context(), withQueue, true)
		require.NoError(t, err, tq)
		require.Equal(t, want, ok, tq)

		ok, err = k.SystemRun(t.Context(), ref, true)
		require.NoError(t, err, tq)
		require.Equal(t, want, ok, tq)
		require.Zero(t, d.calls(), tq)
		require.Empty(t, ns.asked, tq)
	}
}

// testVault is a vault with a fixed test key, for sealing in tests.
func testVault(t *testing.T) *crypto.Vault {
	t.Helper()

	uri := "testing://" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	kek, err := crypto.NewKeyFactory().Create(t.Context(), uri)
	require.NoError(t, err)

	r, err := crypto.NewKEKRegistry(crypto.WithDefaultKey(kek))
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })

	v, err := crypto.NewVault(r, crypto.WithDefaultKeyConfig(crypto.KeyConfig{Duration: time.Hour}))
	require.NoError(t, err)

	return v
}

// rawHistoryCall runs a raw history call for run r through unary, answered
// with a batch of events.
func rawHistoryCall(t *testing.T, unary grpc.UnaryClientInterceptor, r interceptor.RunRef, events ...*history.HistoryEvent) *adminservice.GetWorkflowExecutionRawHistoryV2Response {
	t.Helper()

	req := &adminservice.GetWorkflowExecutionRawHistoryV2Request{
		NamespaceId: r.NamespaceID,
		Execution:   &common.WorkflowExecution{WorkflowId: r.WorkflowID, RunId: r.RunID},
	}
	reply := new(adminservice.GetWorkflowExecutionRawHistoryV2Response)
	err := unary(t.Context(), "/temporal.server.api.adminservice.v1.AdminService/GetWorkflowExecutionRawHistoryV2", req, reply, nil,
		func(_ context.Context, _ string, _, reply any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
			proto.Merge(reply.(proto.Message), historyResp(t, events...))
			return nil
		})
	require.NoError(t, err)

	return reply
}

// A peer can send history naming a local customer run with a forged started
// event on a system queue. Opening it must not teach the seal side that the
// run is a system run: sealing the run later looks it up locally, finds a
// customer run, and seals it.
func TestSystemRunForgedOpenQueueDoesNotReachSeal(t *testing.T) {
	d := &fakeRunDescriber{resp: describeResp(t, "orders")}
	runs := newTestRunKinds(map[string]string{"id": "ns"}, d, &fakeRunObserver{})
	v := testVault(t)
	encryptor := func(reverse bool) *interceptor.AdminEncryptor {
		e, err := interceptor.NewAdminEncryptor(interceptor.AdminEncryptorConfig{
			EncryptorConfig: interceptor.EncryptorConfig{Enabled: true, Vault: v, Reverse: reverse},
			Runs:            runs,
		})
		require.NoError(t, err)

		return e
	}
	outbound, inbound := encryptor(false), encryptor(true)
	ref := interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}

	// The peer's reply opens on the outbound side.
	forged := startedEvent("wf", "temporal-sys-per-ns-tq")
	forged.GetWorkflowExecutionStartedEventAttributes().Input = jsonPayloads("forged")
	rawHistoryCall(t, outbound.Unary, ref, forged)
	require.Zero(t, d.calls(), "the open side took the run's queue from the peer")

	// The local reply seals on the inbound side, with no queue of its own.
	scheduled := &history.HistoryEvent{
		EventId:   5,
		EventType: enums.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED,
		Attributes: &history.HistoryEvent_ActivityTaskScheduledEventAttributes{
			ActivityTaskScheduledEventAttributes: &history.ActivityTaskScheduledEventAttributes{
				Input: jsonPayloads("customer"),
			},
		},
	}
	sealed := rawHistoryCall(t, inbound.Unary, ref, scheduled)

	events, err := serialization.NewSerializer().DeserializeEvents(sealed.GetHistoryBatches()[0])
	require.NoError(t, err)
	in := events[0].GetActivityTaskScheduledEventAttributes().GetInput().GetPayloads()
	require.Len(t, in, 1)
	require.Equal(t, codec.EncryptionEncoding, string(in[0].GetMetadata()["encoding"]), "the customer run's payload is sealed")
	require.NotContains(t, string(in[0].GetData()), "customer")
	require.Equal(t, 1, d.calls(), "the seal side looked the run up")
}

// jsonPayloads is s as one JSON payload.
func jsonPayloads(s string) *common.Payloads {
	return &common.Payloads{Payloads: []*common.Payload{{
		Metadata: map[string][]byte{"encoding": []byte("json/plain")},
		Data:     []byte(`"` + s + `"`),
	}}}
}

// An answer decided from a queue carried on the open side is the peer's word,
// so the seal side looks the run up itself. The open side keeps it.
func TestSystemRunOpenCarriedQueueStaysOnTheOpenSide(t *testing.T) {
	d := &fakeRunDescriber{resp: describeResp(t, "orders")}
	k := newTestRunKinds(map[string]string{"id": "ns"}, d, &fakeRunObserver{})
	ref := interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}
	forged := ref
	forged.TaskQueue = "temporal-sys-per-ns-tq"

	ok, err := k.SystemRun(t.Context(), forged, false)
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = k.SystemRun(t.Context(), ref, false)
	require.NoError(t, err)
	require.True(t, ok, "the open side remembers its own carried answer")
	require.Zero(t, d.calls())

	ok, err = k.SystemRun(t.Context(), ref, true)
	require.NoError(t, err)
	require.False(t, ok, "the seal side decides from the local cluster")
	require.Equal(t, 1, d.calls())
}

// A local lookup is trusted in both directions, so one serves both.
func TestSystemRunLocalLookupServesBothSides(t *testing.T) {
	for _, first := range []bool{true, false} {
		d := &fakeRunDescriber{resp: describeResp(t, "temporal-sys-per-ns-tq")}
		k := newTestRunKinds(map[string]string{"id": "ns"}, d, &fakeRunObserver{})
		ref := interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}

		for _, sealing := range []bool{first, !first} {
			ok, err := k.SystemRun(t.Context(), ref, sealing)
			require.NoError(t, err)
			require.True(t, ok)
		}
		require.Equal(t, 1, d.calls(), "first sealing=%t", first)
	}
}

// Old servers could write history with invalid UTF-8, which the current
// protos refuse. The lookup repairs it as the visitor does, rather than
// failing to classify the run.
func TestSystemRunLookupRepairsInvalidUTF8(t *testing.T) {
	started := startedEvent("wf", "temporal-sys-per-ns-tq")
	started.GetWorkflowExecutionStartedEventAttributes().ContinuedFailure = &failure.Failure{Message: "abcXX"}
	resp := historyResp(t, started)
	// The serializer refuses invalid UTF-8, so it goes in afterwards.
	blob := resp.GetHistoryBatches()[0]
	require.Equal(t, 1, bytes.Count(blob.GetData(), []byte("abcXX")))
	blob.Data = bytes.Replace(blob.GetData(), []byte("abcXX"), []byte("abc\xff\xff"), 1)
	_, err := serialization.NewSerializer().DeserializeEvents(blob)
	require.Error(t, err, "control: the blob holds invalid UTF-8")

	d := &fakeRunDescriber{resp: resp}
	k := newTestRunKinds(map[string]string{"id": "ns"}, d, &fakeRunObserver{})

	ok, err := k.SystemRun(t.Context(), interceptor.RunRef{NamespaceID: "id", WorkflowID: "w", RunID: "r"}, true)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 1, d.calls())
}

func TestRunKindsCheckFailsOnlyWhenRefused(t *testing.T) {
	denied := wireErr(serviceerror.NewPermissionDenied("no", ""))
	unauthenticated := status.Error(codes.Unauthenticated, "who are you")
	down := status.Error(codes.Unavailable, "connection refused")
	notFound := wireErr(serviceerror.NewNotFound("no such run"))

	for _, tt := range []struct {
		name       string
		nsErr      error
		historyErr error
		wantErr    string
	}{
		{name: "both answer", historyErr: notFound},
		{name: "describe namespace denied", nsErr: denied, historyErr: notFound, wantErr: "DescribeNamespace"},
		{name: "raw history denied", historyErr: denied, wantErr: "GetWorkflowExecutionRawHistoryV2"},
		{name: "raw history unauthenticated", historyErr: unauthenticated, wantErr: "GetWorkflowExecutionRawHistoryV2"},
		{name: "cluster unreachable", nsErr: down, historyErr: down},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ns := &fakeDescriber{names: map[string]string{primitives.SystemNamespaceID: systemNamespaceName}, err: tt.nsErr}
			d := &fakeRunDescriber{err: tt.historyErr}
			k := newRunKinds(newNamespaceNames(ns), d, nil, 100, &fakeRunObserver{})

			err := k.check(t.Context(), log.NewTestLogger())
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}

			require.Equal(t, []string{primitives.SystemNamespaceID}, ns.asked, "both calls are made whatever the other answers")
			require.Equal(t, 1, d.calls())
			require.Equal(t, primitives.SystemNamespaceID, d.asked[0].GetNamespaceId())
		})
	}
}
