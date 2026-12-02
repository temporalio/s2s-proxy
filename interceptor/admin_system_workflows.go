package interceptor

import (
	"fmt"

	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/failure/v1"
	"go.temporal.io/api/proxy"

	"github.com/temporalio/s2s-proxy/interceptor/syswf"
)

// SystemWorkflowObserver hears about every group of payloads a system workflow
// policy handled in place of sealing them whole, so a workflow that was given
// one by mistake, or by a user's choice of ID, can be noticed.
type SystemWorkflowObserver interface {
	SystemWorkflowPayloads(policy, direction, namespaceID, workflowID string)
}

// systemWorkflowPayloads returns a copy of opts that leaves the payloads of system
// executions to their policy. See [syswf.For]. The policy seals what it means to
// seal through opts and failures as they were. sealed says what counts as sealed
// when sealing, and is nil when opening.
func systemWorkflowPayloads(
	opts *proxy.VisitPayloadsOptions,
	failures *proxy.VisitFailuresOptions,
	sealed func(*common.Payload) bool,
	obs SystemWorkflowObserver,
) *proxy.VisitPayloadsOptions {
	if opts == nil {
		return nil
	}

	open := sealed == nil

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

		sealer := syswf.Sealer{
			Open: open,
			Payloads: func(ps []*common.Payload) ([]*common.Payload, error) {
				out, err := opts.Visitor(&proxy.VisitPayloadsContext{Context: ctx}, ps)
				return out, markVisitError(err)
			},
			Sealed: sealed,
		}
		if failures != nil {
			sealer.Failures = func(f *failure.Failure) error {
				return markVisitError(proxy.VisitFailures(ctx, f, *failures))
			}
		}

		// The payloads are changed where they are, which is how the policy finds the key one has in its parent.
		for _, p := range ps {
			if err := policy.Payload(syswf.Payload{Parent: ctx.Parent, Payload: p, Sealer: sealer}); err != nil {
				return nil, markVisitError(fmt.Errorf("%s payload: %w", policy.Name, err))
			}
		}

		return ps, nil
	}

	return &wrapped
}

// systemWorkflowFailures returns a copy of opts that leaves the failures of system
// executions to their policy when sealing: a policy for a workflow that never
// replicates leaves them as they are, and any other seals them. Opening is not
// wrapped, since it restores whatever was sealed.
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
		if policy != nil && policy.LeavesFailures() {
			return nil
		}

		return visitor(ctx, f)
	}

	return &wrapped
}
