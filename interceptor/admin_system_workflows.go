package interceptor

import (
	"fmt"

	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/failure/v1"
	"go.temporal.io/api/proxy"
	"google.golang.org/protobuf/proto"

	"github.com/temporalio/s2s-proxy/interceptor/syswf"
)

// SystemWorkflowObserver hears about every group of payloads a system workflow
// policy handled in place of sealing them whole, so a workflow that was given
// one by mistake, or by a user's choice of ID, can be noticed.
type SystemWorkflowObserver interface {
	SystemWorkflowPayloads(policy, direction, namespaceID, workflowID string)
}

// systemWorkflowPayloads returns a copy of opts that leaves the payloads of system
// executions to their policy. See [syswf.For]. The policy seals what it means
// to seal, through opts as they were.
func systemWorkflowPayloads(opts *proxy.VisitPayloadsOptions, open bool, obs SystemWorkflowObserver) *proxy.VisitPayloadsOptions {
	if opts == nil {
		return nil
	}

	wrapped, visitor := *opts, opts.Visitor
	wrapped.Visitor = func(ctx *proxy.VisitPayloadsContext, ps []*common.Payload) ([]*common.Payload, error) {
		info := executionInfo(ctx)
		policy, err := syswf.For(info)
		if err != nil {
			return nil, markVisitError(err)
		}
		if policy == nil {
			return visitor(ctx, ps)
		}
		if obs != nil {
			direction := "seal"
			if open {
				direction = "open"
			}
			obs.SystemWorkflowPayloads(policy.Name, direction, info.NamespaceID, info.WorkflowID)
		}

		out := make([]*common.Payload, len(ps))
		for i, p := range ps {
			out[i] = proto.Clone(p).(*common.Payload)
			err := policy.Payload(syswf.Payload{
				Open:    open,
				Payload: out[i],
				Visit:   func(m *common.Payloads) error { return markVisitError(proxy.VisitPayloads(ctx, m, *opts)) },
			})
			if err != nil {
				return nil, markVisitError(fmt.Errorf("%s payload: %w", policy.Name, err))
			}
		}

		return out, nil
	}

	return &wrapped
}

// systemWorkflowFailures returns a copy of opts that leaves the failures of system
// executions as they are when sealing, whatever their policy. Opening still
// restores them. The system worker cannot decode a sealed failure, and no policy
// has yet shown that its workflow never reads one, so none is sealed.
func systemWorkflowFailures(opts *proxy.VisitFailuresOptions) *proxy.VisitFailuresOptions {
	if opts == nil {
		return nil
	}

	wrapped, visitor := *opts, opts.Visitor
	wrapped.Visitor = func(ctx *proxy.VisitFailuresContext, f *failure.Failure) error {
		policy, err := syswf.For(executionInfo(ctx))
		if err != nil {
			return markVisitError(err)
		}
		if policy != nil {
			return nil
		}

		return visitor(ctx, f)
	}

	return &wrapped
}
