package proxy

import (
	"context"
	"errors"
	"fmt"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/server/api/adminservice/v1"
	servercommon "go.temporal.io/server/common"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/log/tag"
	"go.temporal.io/server/common/primitives"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/temporalio/s2s-proxy/interceptor"
	"github.com/temporalio/s2s-proxy/metrics"
)

const (
	systemNamespaceName = "temporal-system"
	runLookupTimeout    = 10 * time.Second
	// A resend can be waiting on the proxy while the receiver holds the run's
	// lock. Give local opening lookups a short deadline so the sender still
	// has time to answer before the resend expires.
	localOpenLookupTimeout = 2 * time.Second
)

type (
	// runDescriber is the part of the admin service runKinds calls. It reads a
	// run's raw history rather than describing the run, because a namespace in
	// replication state HANDOVER refuses every call about its workflows except
	// the replication ones (server allowedMethodsDuringHandover), and a lookup
	// it refuses would stall the replication the handover is waiting for.
	runDescriber interface {
		GetWorkflowExecutionRawHistoryV2(context.Context, *adminservice.GetWorkflowExecutionRawHistoryV2Request, ...grpc.CallOption) (*adminservice.GetWorkflowExecutionRawHistoryV2Response, error)
	}

	// runKinds says whether a workflow run is a Temporal system run. The
	// decision uses the run's task queue (or its namespace being
	// temporal-system), never its workflow type or ID, which a user can choose.
	// The task queue comes from the visited message when it carried one, and
	// otherwise from local history. On the opening side, a failed local
	// history lookup falls back to the sending cluster's history.
	//
	// Answers are cached by direction. A local lookup is trusted both ways, so
	// it is cached for both. An answer decided from a carried queue is cached
	// only for the direction that carried it. Answers from the sending
	// cluster's history also stay on the opening side: the seal side must
	// never act on a queue reported by the peer. Failed lookups are not
	// cached, since a missing run or namespace may become available later.
	runKinds struct {
		names  *namespaceNames
		local  runDescriber
		sender runDescriber
		obs    interceptor.RunObserver
		cache  *lru.Cache[runCacheKey, bool]
		group  singleflight.Group
	}

	// runCacheKey identifies a run, and the direction asking, in the runKinds
	// cache. It is a struct, not a joined string, since a workflow ID can hold
	// any separator.
	runCacheKey struct {
		ns, workflow, run string
		sealing           bool
	}
)

func newRunKinds(names *namespaceNames, local, sender runDescriber, size int, obs interceptor.RunObserver) *runKinds {
	cache, err := lru.New[runCacheKey, bool](size)
	if err != nil {
		panic(fmt.Sprintf("run kinds cache size %d: %v", size, err))
	}

	return &runKinds{names: names, local: local, sender: sender, obs: obs, cache: cache}
}

func (k *runKinds) SystemRun(ctx context.Context, r interceptor.RunRef, sealing bool) (bool, error) {
	// Everything that can be decided from the ref alone is, so a connection
	// whose runs are all decided here never needs to resolve a namespace.
	if r.NamespaceID == primitives.SystemNamespaceID {
		return true, nil
	}
	key := runCacheKey{ns: r.NamespaceID, workflow: r.WorkflowID, run: r.RunID, sealing: sealing}
	complete := r.WorkflowID != "" && r.RunID != ""
	if r.TaskQueue != "" {
		system := primitives.IsInternalPerNsTaskQueue(r.TaskQueue)
		// Later tasks of the run carry no queue; remembering the answer spares
		// them a lookup. Only for this direction, since the queue is only as
		// trustworthy as the side it came from.
		if complete {
			k.cache.Add(key, system)
		}

		return system, nil
	}
	if !complete {
		return false, nil
	}

	if system, ok := k.cache.Get(key); ok {
		return system, nil
	}

	name, err := k.names.LocalName(ctx, r.NamespaceID)
	if namespaceMissing(err) {
		// The run's namespace does not exist here, so it cannot be a system
		// run. Binding decides what becomes of its payloads, as without this
		// classifier: strict fails them, permissive seals under the
		// replication key's name.
		k.obs.RunNotFound(r.NamespaceID)

		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to classify run: %w", err)
	}
	if name == systemNamespaceName {
		k.addLocal(key, true)

		return true, nil
	}

	// One flight per direction: the check inside reads this direction's
	// cache, and the open side's can hold answers the seal side must not get.
	system, err, _ := k.group.Do(key.String(), func() (any, error) {
		// A flight that finished after the check above has cached its answer.
		if system, ok := k.cache.Get(key); ok {
			return system, nil
		}

		return k.describe(ctx, key, r)
	})
	if err != nil {
		return false, err
	}

	return system.(bool), nil
}

// addLocal caches system, an answer from the local cluster, for both
// directions.
func (k *runKinds) addLocal(key runCacheKey, system bool) {
	key.sealing = true
	k.cache.Add(key, system)
	key.sealing = false
	k.cache.Add(key, system)
}

// describe reads the run's task queue from its started event and caches the
// answer. A run arriving from the peer may not have been applied locally yet.
// It keeps ctx's values but not its cancellation.
func (k *runKinds) describe(ctx context.Context, key runCacheKey, r interceptor.RunRef) (any, error) {
	ctx = context.WithoutCancel(ctx)
	req := &adminservice.GetWorkflowExecutionRawHistoryV2Request{
		NamespaceId: r.NamespaceID,
		Execution:   &common.WorkflowExecution{WorkflowId: r.WorkflowID, RunId: r.RunID},
		// From the first event to the end of the current branch: an end
		// event with no version means the end. The frontend refuses a request
		// naming neither end.
		EndEventId: servercommon.EndEventID,
		// The started event is in the first batch.
		MaximumPageSize: 1,
	}
	localTimeout := runLookupTimeout
	if !key.sealing {
		localTimeout = localOpenLookupTimeout
	}
	system, localErr := readRunKind(ctx, k.local, req, localTimeout)
	if localErr == nil {
		k.addLocal(key, system)
		return system, nil
	}

	localMissing := isNotFound(localErr)
	if localMissing {
		k.obs.RunNotFound(r.NamespaceID)
	}
	localErr = fmt.Errorf("failed to read local history of run %q: %w", r.RunID, localErr)
	if key.sealing {
		if localMissing {
			return false, nil
		}
		return false, localErr
	}

	system, senderErr := readRunKind(ctx, k.sender, req, runLookupTimeout)
	if localMissing && isNotFound(senderErr) {
		// A stale task can outlive its history on both clusters. Let the
		// target handle it without caching a classification.
		return false, nil
	}
	if senderErr != nil {
		senderErr = fmt.Errorf("failed to read sender history of run %q: %w", r.RunID, senderErr)
		if localMissing {
			return false, senderErr
		}
		return false, errors.Join(localErr, senderErr)
	}
	k.cache.Add(key, system)

	return system, nil
}

func readRunKind(ctx context.Context, client runDescriber, req *adminservice.GetWorkflowExecutionRawHistoryV2Request, timeout time.Duration) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	resp, err := client.GetWorkflowExecutionRawHistoryV2(ctx, req)
	if err != nil {
		return false, err
	}
	tq, err := startedTaskQueue(resp.GetHistoryBatches())
	if err != nil {
		return false, err
	}

	return primitives.IsInternalPerNsTaskQueue(tq), nil
}

// check makes both calls a lookup takes, DescribeNamespace and
// GetWorkflowExecutionRawHistoryV2, about the temporal-system namespace and a
// run that does not exist, with whatever credentials the local connection
// attaches. It returns an error naming each call the local cluster refused,
// with PermissionDenied or Unauthenticated: one refused now would fail every
// lookup, and with it replication. Any other answer, the cluster being
// unreachable included, is logged and passes, so the proxy does not depend on
// starting after the cluster.
func (k *runKinds) check(ctx context.Context, logger log.Logger) error {
	var refusals []error
	verify := func(call string, err error) {
		switch {
		case err == nil:
		case refused(err):
			refusals = append(refusals, fmt.Errorf("%s refused: %w", call, err))
		default:
			logger.Warn("Could not check that the local cluster allows the lookups system workflows take",
				tag.NewStringTag("call", call), tag.Error(err))
		}
	}

	_, err := k.names.LocalName(ctx, primitives.SystemNamespaceID)
	verify("DescribeNamespace", err)

	ctx, cancel := context.WithTimeout(ctx, runLookupTimeout)
	defer cancel()
	_, err = k.local.GetWorkflowExecutionRawHistoryV2(ctx, &adminservice.GetWorkflowExecutionRawHistoryV2Request{
		NamespaceId: primitives.SystemNamespaceID,
		Execution:   &common.WorkflowExecution{WorkflowId: "s2s-proxy-startup-check", RunId: "00000000-0000-0000-0000-000000000000"},
		EndEventId:  servercommon.EndEventID,
		// The run does not exist, so NotFound is the expected answer.
		MaximumPageSize: 1,
	})
	if isNotFound(err) {
		err = nil
	}
	verify("GetWorkflowExecutionRawHistoryV2", err)

	if len(refusals) > 0 {
		return fmt.Errorf("the local cluster refuses the lookups encryption.systemWorkflows needs, so grant the credentials the proxy uses there both calls or turn it off: %w", errors.Join(refusals...))
	}

	return nil
}

// refused reports a call the cluster turned down for the caller's credentials.
func refused(err error) bool {
	if errors.As(err, new(*serviceerror.PermissionDenied)) {
		return true
	}

	switch status.Code(err) {
	case codes.PermissionDenied, codes.Unauthenticated:
		return true
	default:
		return false
	}
}

// startedTaskQueue returns the task queue a run's history says it was started
// on. The first event of the first batch is the run's start.
func startedTaskQueue(batches []*common.DataBlob) (string, error) {
	if len(batches) == 0 {
		return "", errors.New("no history")
	}

	events, err := interceptor.DeserializeEvents(batches[0])
	if err != nil {
		return "", err
	}
	if len(events) == 0 {
		return "", errors.New("empty first history batch")
	}

	attrs := events[0].GetWorkflowExecutionStartedEventAttributes()
	if attrs == nil {
		return "", fmt.Errorf("first event is %s, not the start", events[0].GetEventType())
	}

	queue := attrs.GetTaskQueue().GetName()
	if queue == "" {
		return "", errors.New("started event has no task queue")
	}

	return queue, nil
}

// String is the key singleflight shares calls by. NUL cannot appear in IDs.
func (k runCacheKey) String() string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%t", k.ns, k.workflow, k.run, k.sealing)
}

// asServiceError converts a gRPC status back to its service error. Over gRPC,
// NotFound and NamespaceNotFound both arrive as code NotFound, told apart by
// their details.
func asServiceError(err error) error {
	if _, ok := status.FromError(err); ok {
		return serviceerror.FromStatus(status.Convert(err))
	}

	return err
}

// isNotFound reports a run the cluster does not know. A missing namespace is
// not that: the run's kind is then unknown, so it is a failure.
func isNotFound(err error) bool {
	return err != nil && errors.As(asServiceError(err), new(*serviceerror.NotFound))
}

// namespaceMissing reports that a namespace lookup failed because the
// namespace does not exist, as opposed to the lookup itself failing.
func namespaceMissing(err error) bool {
	if err == nil {
		return false
	}
	err = asServiceError(err)

	return errors.As(err, new(*serviceerror.NamespaceNotFound)) || errors.As(err, new(*serviceerror.NotFound))
}

// runObserver counts run classification outcomes and logs the failures,
// throttled, since every payload of an unclassifiable run is reported.
type runObserver struct {
	logger log.Logger
}

func newRunObserver(logger log.Logger) runObserver {
	return runObserver{logger: log.NewThrottledLogger(logger, func() float64 { return 1 })}
}

func (o runObserver) SystemPassed(ns string) {
	metrics.EncryptionSystemPassed.WithLabelValues(ns).Inc()
}

func (o runObserver) SystemSealed(ns, reason string) {
	metrics.EncryptionSystemSealed.WithLabelValues(ns, reason).Inc()
}

func (o runObserver) RunNotFound(ns string) {
	metrics.EncryptionRunNotFound.WithLabelValues(ns).Inc()
}

func (o runObserver) NestedOpenSkipped(ns, reason string, err error) {
	metrics.EncryptionNestedOpenSkipped.WithLabelValues(reason).Inc()
	o.logger.Warn("Passed a system workflow payload on without opening what is nested inside: the proxy could not decode it",
		tag.NewStringTag("namespace_id", ns), tag.NewStringTag("reason", reason), tag.Error(err))
}

func (o runObserver) ClassifyFailed(ns string, err error) {
	metrics.EncryptionRunClassifyFailures.WithLabelValues(ns).Inc()
	o.logger.Warn("Admin message failed: its workflow run could not be classified as system or not",
		tag.NewStringTag("namespace_id", ns), tag.Error(err))
}
