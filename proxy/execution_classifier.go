package proxy

import (
	"context"
	"errors"
	"fmt"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	adminservice "go.temporal.io/server/api/adminservice/v1"
	"go.temporal.io/server/common/cache"
	"go.temporal.io/server/common/payload"
	"go.temporal.io/server/common/persistence/serialization"
	"go.temporal.io/server/common/primitives"
	"go.temporal.io/server/common/searchattribute/sadefs"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/temporalio/s2s-proxy/interceptor"
	"github.com/temporalio/s2s-proxy/metrics"
)

const (
	executionCacheSize        = 16_384
	executionLookupBurst      = 8
	executionLookupsPerSecond = 50
	executionLookupTimeout    = 5 * time.Second
)

type rawHistoryReader interface {
	GetWorkflowExecutionRawHistoryV2(context.Context, *adminservice.GetWorkflowExecutionRawHistoryV2Request, ...grpc.CallOption) (*adminservice.GetWorkflowExecutionRawHistoryV2Response, error)
}

type executionClassifier struct {
	lifetime context.Context
	client   rawHistoryReader
	cache    cache.Cache
	lookups  singleflight.Group
	slots    *semaphore.Weighted
	rate     *rate.Limiter
}

func newExecutionClassifier(lifetime context.Context, client rawHistoryReader) *executionClassifier {
	return &executionClassifier{
		lifetime: lifetime,
		client:   client,
		cache:    cache.New(executionCacheSize, nil),
		slots:    semaphore.NewWeighted(executionLookupBurst),
		rate:     rate.NewLimiter(executionLookupsPerSecond, executionLookupBurst),
	}
}

func (c *executionClassifier) Classify(ctx context.Context, key interceptor.ExecutionKey, start *historypb.HistoryEvent) (interceptor.ExecutionClass, error) {
	if start != nil {
		class, err := classifyExecutionStart(start)
		if err == nil {
			c.cache.Put(key, class)
			recordExecutionExemption(class)
		}
		return class, err
	}
	if cached := c.cache.Get(key); cached != nil {
		class := cached.(interceptor.ExecutionClass)
		recordExecutionExemption(class)
		return class, nil
	}

	done := c.lookups.DoChan(fmt.Sprintf("%q/%q/%q", key.NamespaceID, key.WorkflowID, key.RunID), func() (any, error) {
		if cached := c.cache.Get(key); cached != nil {
			return cached, nil
		}
		class, err := c.lookup(ctx, key)
		if err == nil {
			c.cache.Put(key, class)
		}
		return class, err
	})
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case result := <-done:
		if result.Err != nil {
			return "", result.Err
		}
		class := result.Val.(interceptor.ExecutionClass)
		recordExecutionExemption(class)
		return class, nil
	}
}

func (c *executionClassifier) lookup(ctx context.Context, key interceptor.ExecutionKey) (_ interceptor.ExecutionClass, err error) {
	// A shared lookup keeps the caller's credentials and is bounded by the
	// connection lifetime and its own deadline.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), executionLookupTimeout)
	defer cancel()
	stop := context.AfterFunc(c.lifetime, cancel)
	defer stop()
	defer func() {
		outcome := "success"
		if err != nil {
			outcome = "error"
		}
		metrics.EncryptionExecutionLookups.WithLabelValues(outcome).Inc()
	}()
	if err := c.slots.Acquire(ctx, 1); err != nil {
		return "", fmt.Errorf("admit replication execution lookup: %w", err)
	}
	defer c.slots.Release(1)
	if err := c.rate.Wait(ctx); err != nil {
		return "", fmt.Errorf("rate limit replication execution lookup: %w", err)
	}

	// Use the same first-batch request as the server's state replicator.
	outgoing, _ := metadata.FromOutgoingContext(ctx)
	outgoing = outgoing.Copy()
	outgoing.Set("xdc-redirection", "false")
	resp, err := c.client.GetWorkflowExecutionRawHistoryV2(
		metadata.NewOutgoingContext(ctx, outgoing),
		&adminservice.GetWorkflowExecutionRawHistoryV2Request{
			NamespaceId:     key.NamespaceID,
			Execution:       &commonpb.WorkflowExecution{WorkflowId: key.WorkflowID, RunId: key.RunID},
			StartEventId:    1,
			EndEventId:      2,
			MaximumPageSize: 1,
		})
	if err != nil {
		return "", fmt.Errorf("read start of replication execution %q/%q/%q: %w", key.NamespaceID, key.WorkflowID, key.RunID, err)
	}
	batches := resp.GetHistoryBatches()
	if len(batches) == 0 {
		return "", errors.New("replication execution has no first history batch")
	}
	events, err := serialization.NewSerializer().DeserializeEvents(batches[0])
	if err != nil {
		return "", fmt.Errorf("decode replication execution start: %w", err)
	}
	if len(events) == 0 {
		return "", errors.New("replication execution has an empty first history batch")
	}
	return classifyExecutionStart(events[0])
}

type systemWorkflow struct {
	class    interceptor.ExecutionClass
	division string
}

var systemWorkflows = map[string]systemWorkflow{
	"temporal-sys-scheduler-workflow":                 {"scheduler", "TemporalScheduler"},
	"temporal-sys-dummy-workflow":                     {"scheduler_sentinel", "TemporalSchedulerSentinel"},
	"temporal-sys-batch-workflow":                     {"batch", "TemporalBatcher"},
	"temporal-sys-batch-workflow-protobuf":            {"batch", "TemporalBatcher"},
	"temporal-sys-worker-deployment-workflow":         {"worker_deployment", "TemporalWorkerDeployment"},
	"temporal-sys-worker-deployment-version-workflow": {"worker_deployment_version", "TemporalWorkerDeployment"},
}

func classifyExecutionStart(event *historypb.HistoryEvent) (interceptor.ExecutionClass, error) {
	start := event.GetWorkflowExecutionStartedEventAttributes()
	if event.GetEventId() != 1 || event.GetEventType() != enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED || start == nil || start.GetWorkflowType().GetName() == "" {
		return "", errors.New("replication execution is missing a valid start event")
	}
	workflow, ok := systemWorkflows[start.GetWorkflowType().GetName()]
	if !ok || start.GetTaskQueue().GetName() != primitives.PerNSWorkerTaskQueue {
		return "", nil
	}
	var division string
	value := start.GetSearchAttributes().GetIndexedFields()[sadefs.TemporalNamespaceDivision]
	if value == nil || payload.Decode(value, &division) != nil {
		return "", nil
	}
	if division == workflow.division || (workflow.class == "batch" && division == "TemporalAdminBatcher") {
		return workflow.class, nil
	}
	return "", nil
}

func recordExecutionExemption(class interceptor.ExecutionClass) {
	if class != "" {
		metrics.EncryptionExecutionExemptions.WithLabelValues(string(class)).Inc()
	}
}
