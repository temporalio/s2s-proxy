package interceptor

import (
	"context"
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

	wrapped, visitor, hook := *opts, opts.Visitor, opts.ContextHook
	wrapped.ContextHook = func(ctx context.Context, m proto.Message) (context.Context, error) {
		if hook != nil {
			var err error
			if ctx, err = hook(ctx, m); err != nil {
				return nil, err
			}
		}
		if memo, ok := m.(*common.Memo); ok {
			ctx = withMemoEntries(ctx, memo)
		}
		return ctx, nil
	}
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
			key, memo := memoKey(ctx, p)
			out[i] = proto.Clone(p).(*common.Payload)
			err := policy.Payload(syswf.Payload{
				Open:    open,
				Payload: out[i],
				Memo:    memo,
				MemoKey: key,
				Visit:   func(m proto.Message) error { return markVisitError(proxy.VisitPayloads(ctx, m, *opts)) },
			})
			if err != nil {
				return nil, markVisitError(fmt.Errorf("%s payload: %w", policy.Name, err))
			}
		}

		return out, nil
	}

	return &wrapped
}

// memoKey returns the key of the memo entry p is, and whether it is one: from
// the context for a memo a server-internal message holds, or else from the
// entries withMemoEntries took of the public memo p's visit is in.
func memoKey(ctx *proxy.VisitPayloadsContext, p *common.Payload) (string, bool) {
	if key, ok := memoKeyFrom(ctx); ok {
		return key, true
	}

	if _, ok := ctx.Parent.(*common.Memo); !ok {
		return "", false
	}

	// An entry whose key cannot be found is still a memo entry, and so the
	// user's unless a policy names it.
	entries, _ := ctx.Value(memoEntriesKey{}).(map[*common.Payload]string)
	return entries[p], true
}

// memoEntriesKey is where withMemoEntries leaves the key of each payload of
// the memo about to be visited.
type memoEntriesKey struct{}

// withMemoEntries returns ctx carrying the key of each of memo's payloads. The
// visitor may run on many entries at once, each writing its result back into
// the memo's map, so the keys are taken before the visit starts rather than
// read from the map during it.
func withMemoEntries(ctx context.Context, memo *common.Memo) context.Context {
	entries := make(map[*common.Payload]string, len(memo.GetFields()))
	for key, p := range memo.GetFields() {
		entries[p] = key
	}

	return context.WithValue(ctx, memoEntriesKey{}, entries)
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
