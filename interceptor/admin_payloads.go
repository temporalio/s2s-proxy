package interceptor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"go.temporal.io/api/common/v1"
	"go.temporal.io/api/history/v1"
	"go.temporal.io/api/proxy"
	persistence "go.temporal.io/server/api/persistence/v1"
	adminproxy "go.temporal.io/server/proxy"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	s2scommon "github.com/temporalio/s2s-proxy/common"
)

// AdminVisitOptions configures a visit over an admin service message.
type AdminVisitOptions struct {
	// PayloadOptions is passed to proxy.VisitPayloads for every public API message
	// reached, and its Visitor is called directly for payloads held by
	// server-internal messages. SkipSearchAttributes applies to both.
	PayloadOptions *proxy.VisitPayloadsOptions
	// Opaque is called with the path and contents of every non-empty field whose
	// payloads cannot be reached, such as HSM state and CHASM data whose type
	// cannot be resolved. The visitor does not know which direction it runs in,
	// so the caller decides: an error stops the visit, nil lets the data through
	// as it is.
	Opaque func(path string, data []byte) error
	// FailureOptions, when set, is passed to proxy.VisitFailures for every public
	// API message reached and for the history events in every event blob, so
	// failures get the same coverage as payloads. Optional.
	FailureOptions *proxy.VisitFailuresOptions
	// FailuresAfter visits failures after payloads rather than before. Opening
	// has to open the encoded attributes before restoring them, while sealing has
	// to encode them before they are sealed.
	FailuresAfter bool

	// sealedWhole, when set, is told of each payload visitNested hands to the
	// visitor whole because sealing could not look into it or keep it readable,
	// and the reason, for metrics.
	sealedWhole func(p *common.Payload, reason string)
}

// VisitAdminPayloads calls opts.Payloads.Visitor for every payload in msg, an
// admin service request or response, including the replication tasks, history
// tasks, history events, and CHASM state inside it, and reports opaque data it
// cannot see into to opts.Opaque. Messages that are not admin service messages,
// or what they carry, are left alone.
//
// Search attributes are skipped when opts.Payloads.SkipSearchAttributes is set.
func VisitAdminPayloads(ctx context.Context, msg proto.Message, opts AdminVisitOptions) error {
	if opts.PayloadOptions == nil || opts.PayloadOptions.Visitor == nil {
		return errors.New("visiting admin payloads requires a payload visitor")
	}
	if opts.Opaque == nil {
		return errors.New("visiting admin payloads requires an opaque data handler")
	}
	if !isAdminMessage(msg) {
		return nil
	}

	return visitAdminPayloads(ctx, msg, opts)
}

// isAdminMessage reports whether msg is a server-internal message the upstream
// walker accepts: an admin service message, or something one carries. The
// walker accepts public API messages too, which this proxy leaves alone at the
// root.
func isAdminMessage(msg proto.Message) bool {
	if msg == nil {
		return false
	}

	name := msg.ProtoReflect().Descriptor().FullName()
	return !strings.HasPrefix(string(name), "temporal.api.") && adminproxy.Covers(name)
}

// visitAdminPayloads walks msg with the upstream admin walker, recording on the
// context the run, memo, and run history each part belongs to.
func visitAdminPayloads(ctx context.Context, msg proto.Message, opts AdminVisitOptions) error {
	return adminproxy.Visit(ctx, msg, adminproxy.VisitOptions{
		Payloads:      opts.PayloadOptions,
		Failures:      opts.FailureOptions,
		FailuresAfter: opts.FailuresAfter,
		Opaque: func(_ context.Context, path string, data []byte) error {
			return opts.Opaque(path, data)
		},
		EventBlobFallback: repairEventBlob,
		MessageHook:       scopeMessage,
	})
}

// scopeMessage is the walker's MessageHook. It puts on ctx what m tells the
// payloads below it: the run m names, the keys of the memo it holds, and, for
// the events of a run's own history, the run's task queue.
//
// The walker puts the namespace ID of a message with a namespace_id field on
// the context itself. Mutable state keeps its ID in its execution info, while
// its activities and CHASM nodes sit beside that, not under it, so the ID is
// put on the context here for everything in it.
func scopeMessage(ctx context.Context, m proto.Message) (context.Context, error) {
	switch m := m.(type) {
	case *history.History:
		if p, ok := adminproxy.PathFromContext(ctx); ok && runHistoryBlobs[p.FieldName()] {
			ctx = withStartedTaskQueue(ctx, m.GetEvents())
		}

		return ctx, nil
	case *persistence.WorkflowMutableState:
		ctx = adminproxy.WithNamespaceID(ctx, m.GetExecutionInfo().GetNamespaceId())
	case *persistence.WorkflowMutableStateMutation:
		ctx = adminproxy.WithNamespaceID(ctx, m.GetExecutionInfo().GetNamespaceId())
	}

	s := scopeOf(m.ProtoReflect().Descriptor())
	if s.run != nil {
		ctx = withRun(ctx, s.run(m))
	}
	if s.memo != nil {
		ctx = withMemo(ctx, memoOf(m, s.memo))
	}

	return ctx, nil
}

// runHistoryBlobs are the event blob fields holding the history of the run
// their message names, as opposed to a continue-as-new run's events (visited
// under the parent's run) or events reapplied from elsewhere. A started event
// at the head of one is that run's start, so the run's task queue is read from
// it. A field left out only costs the classifier a lookup.
var runHistoryBlobs = map[protoreflect.FullName]bool{
	"temporal.server.api.replication.v1.HistoryTaskAttributes.events":                              true,
	"temporal.server.api.replication.v1.HistoryTaskAttributes.events_batches":                      true,
	"temporal.server.api.replication.v1.BackfillHistoryTaskAttributes.event_batches":               true,
	"temporal.server.api.replication.v1.VersionedTransitionArtifact.event_batches":                 true,
	"temporal.server.api.adminservice.v1.GetWorkflowExecutionRawHistoryV2Response.history_batches": true,
	"temporal.server.api.adminservice.v1.GetWorkflowExecutionRawHistoryResponse.history_batches":   true,
	"temporal.server.api.adminservice.v1.ImportWorkflowExecutionRequest.history_batches":           true,
}

// messageScope is what a message type names for the payloads below it. A nil
// field names nothing.
type messageScope struct {
	// run reads the run a message of the type names.
	run func(proto.Message) RunRef
	// memo is the type's memo field, a map of payloads.
	memo protoreflect.FieldDescriptor
}

// scopes caches messageScope by message type.
var scopes sync.Map // protoreflect.FullName -> messageScope

// scopeOf returns the messageScope of messages of type md.
func scopeOf(md protoreflect.MessageDescriptor) messageScope {
	if s, ok := scopes.Load(md.FullName()); ok {
		return s.(messageScope)
	}

	s := messageScope{run: runReader(md)}
	if f := md.Fields().ByName("memo"); isMemoMap(f) {
		s.memo = f
	}
	scopes.Store(md.FullName(), s)

	return s
}

// runReader returns how to read the run a message of type md names, or nil
// when it names none. Mutable state, in full or as a mutation, names its run
// in its execution info and state. Any other message names one with string
// namespace_id, workflow_id, and run_id fields of its own. A message with a
// run_id but no workflow_id, such as NewRunInfo, names no run, so a
// continue-as-new run is visited under its parent's.
func runReader(md protoreflect.MessageDescriptor) func(proto.Message) RunRef {
	switch md.FullName() {
	case "temporal.server.api.persistence.v1.WorkflowMutableState":
		return func(m proto.Message) RunRef {
			s := m.(*persistence.WorkflowMutableState)
			return mutableStateRun(s.GetExecutionInfo(), s.GetExecutionState())
		}
	case "temporal.server.api.persistence.v1.WorkflowMutableStateMutation":
		return func(m proto.Message) RunRef {
			s := m.(*persistence.WorkflowMutableStateMutation)
			return mutableStateRun(s.GetExecutionInfo(), s.GetExecutionState())
		}
	}

	ns, wf, run := stringField(md, "namespace_id"), stringField(md, "workflow_id"), stringField(md, "run_id")
	if ns == nil || wf == nil || run == nil {
		return nil
	}

	return func(m proto.Message) RunRef {
		r := m.ProtoReflect()
		return RunRef{NamespaceID: r.Get(ns).String(), WorkflowID: r.Get(wf).String(), RunID: r.Get(run).String()}
	}
}

// mutableStateRun is the run mutable state with info and state names.
func mutableStateRun(info *persistence.WorkflowExecutionInfo, state *persistence.WorkflowExecutionState) RunRef {
	return RunRef{
		NamespaceID: info.GetNamespaceId(),
		WorkflowID:  info.GetWorkflowId(),
		RunID:       state.GetRunId(),
		TaskQueue:   info.GetTaskQueue(),
	}
}

// stringField returns md's singular string field called name, or nil.
func stringField(md protoreflect.MessageDescriptor, name protoreflect.Name) protoreflect.FieldDescriptor {
	f := md.Fields().ByName(name)
	if f == nil || f.Kind() != protoreflect.StringKind || f.Cardinality() == protoreflect.Repeated {
		return nil
	}

	return f
}

// isMemoMap reports whether f is a memo held as a map of payloads.
func isMemoMap(f protoreflect.FieldDescriptor) bool {
	return f != nil && f.IsMap() && f.MapKey().Kind() == protoreflect.StringKind &&
		f.MapValue().Message() != nil && f.MapValue().Message().FullName() == payloadName
}

// memoOf returns the memo map f of m.
func memoOf(m proto.Message, f protoreflect.FieldDescriptor) map[string]*common.Payload {
	r := m.ProtoReflect()
	if !r.Has(f) {
		return nil
	}

	memo := map[string]*common.Payload{}
	r.Get(f).Map().Range(func(k protoreflect.MapKey, v protoreflect.Value) bool {
		memo[k.String()] = v.Message().Interface().(*common.Payload)
		return true
	})

	return memo
}

// RunRef names the workflow run the part of an admin message being visited
// belongs to.
type RunRef struct {
	NamespaceID string
	WorkflowID  string
	RunID       string
	// TaskQueue is set by parts that carry the run's execution info, and by
	// the parts nested in them.
	TaskQueue string
}

// runKey is where scopeMessage leaves the RunRef of the part of an admin
// message being visited.
type runKey struct{}

// withRun returns ctx carrying r, the run the part of an admin message about to
// be visited belongs to. scopeMessage calls this for each part that names a
// run, and the payloads below it see that part's run. A new run from
// continue-as-new is visited under its parent's run, since it names no
// workflow of its own.
//
// Parts nest: a task can hold a mutation of its run's state, and a partial
// mutation can leave its own IDs empty. So an empty NamespaceID, WorkflowID,
// RunID, or TaskQueue in r is taken from the run already on ctx, while
// non-empty ones win.
func withRun(ctx context.Context, r RunRef) context.Context {
	if outer, ok := runFrom(ctx); ok {
		r.NamespaceID = cmp.Or(r.NamespaceID, outer.NamespaceID)
		r.WorkflowID = cmp.Or(r.WorkflowID, outer.WorkflowID)
		r.RunID = cmp.Or(r.RunID, outer.RunID)
		r.TaskQueue = cmp.Or(r.TaskQueue, outer.TaskQueue)
	}
	return context.WithValue(ctx, runKey{}, r)
}

// runFrom returns the run withRun put on ctx, and whether there was one.
func runFrom(ctx context.Context) (RunRef, bool) {
	r, ok := ctx.Value(runKey{}).(RunRef)
	return r, ok
}

// memoKeysKey is where the key of each memo value about to be visited is
// left, by payload.
type memoKeysKey struct{}

// withMemo returns ctx carrying the key of each value of memo, the memo about
// to be visited, so a visitor can tell which key a payload is under.
// scopeMessage calls it for server-internal messages holding a memo as a map,
// and memoContextHook for public Memo messages. The keys are copied first:
// visiting writes payloads back into the map, concurrently for public
// messages, so the map itself cannot be read while it is visited.
func withMemo(ctx context.Context, memo map[string]*common.Payload) context.Context {
	if len(memo) == 0 {
		return ctx
	}

	keys := make(map[*common.Payload]string, len(memo))
	for k, v := range memo {
		keys[v] = k
	}

	return context.WithValue(ctx, memoKeysKey{}, keys)
}

// memoKeyOf returns the memo key p was found under by withMemo, and whether p
// is a memo value at all.
func memoKeyOf(ctx context.Context, p *common.Payload) (string, bool) {
	keys, _ := ctx.Value(memoKeysKey{}).(map[*common.Payload]string)
	key, ok := keys[p]
	return key, ok
}

// heartbeatDetails are the fields holding an activity's heartbeat details.
// They reach the payload visitor as a bare Payloads whose parent says nothing
// about the field, so they are told by the path the walker records.
var heartbeatDetails = map[protoreflect.FullName]bool{
	"temporal.server.api.replication.v1.SyncActivityTaskAttributes.details":      true,
	"temporal.server.api.persistence.v1.ActivityInfo.last_heartbeat_details":     true,
	"temporal.server.chasm.lib.activity.proto.v1.ActivityHeartbeatState.details": true,
}

// inHeartbeatDetails reports whether ctx is the visit context of heartbeat
// details.
func inHeartbeatDetails(ctx context.Context) bool {
	p, ok := adminproxy.PathFromContext(ctx)
	return ok && heartbeatDetails[p.FieldName()]
}

// memoContextHook is a proxy.VisitPayloadsOptions ContextHook that calls
// withMemo on entering a Memo, and next, when set, on every message.
func memoContextHook(next func(context.Context, proto.Message) (context.Context, error)) func(context.Context, proto.Message) (context.Context, error) {
	return func(ctx context.Context, m proto.Message) (context.Context, error) {
		if memo, ok := m.(*common.Memo); ok {
			ctx = withMemo(ctx, memo.GetFields())
		}
		if next == nil {
			return ctx, nil
		}

		return next(ctx, m)
	}
}

// visitPublic visits m's payloads, and its failures when opts has failure work,
// in the order opts asks for.
func visitPublic(ctx context.Context, opts AdminVisitOptions, m proto.Message) error {
	payloads := func() error { return proxy.VisitPayloads(ctx, m, *opts.PayloadOptions) }
	if opts.FailureOptions == nil {
		return payloads()
	}

	failures := func() error { return proxy.VisitFailures(ctx, m, *opts.FailureOptions) }
	first, second := failures, payloads
	if opts.FailuresAfter {
		first, second = payloads, failures
	}

	if err := first(); err != nil {
		return err
	}

	return second()
}

// repairEventBlob is the walker's EventBlobFallback. It repairs the invalid
// UTF-8 old servers could write, which the current protos refuse. Any other
// decode error fails the visit rather than passing the blob along unread.
func repairEventBlob(_ context.Context, blob *common.DataBlob, decodeErr error) ([]*history.HistoryEvent, error) {
	return repairEvents(blob, decodeErr)
}

// DeserializeEvents decodes a blob of serialized history events, repairing
// the invalid UTF-8 old servers could write, which the current protos refuse.
func DeserializeEvents(blob *common.DataBlob) ([]*history.HistoryEvent, error) {
	events, err := serializer.DeserializeEvents(blob)
	if err == nil {
		return events, nil
	}

	return repairEvents(blob, err)
}

// repairEvents decodes blob, which failed to decode with err, after repairing
// its invalid UTF-8. It fails with err when err is no UTF-8 error or there is
// nothing to repair.
func repairEvents(blob *common.DataBlob, err error) ([]*history.HistoryEvent, error) {
	if !s2scommon.IsInvalidUTF8Error(err) {
		return nil, fmt.Errorf("failed to deserialize history events: %w", err)
	}

	repaired, changed, rerr := tryRepairInvalidUTF8InBlob(blob)
	if rerr != nil {
		return nil, fmt.Errorf("failed to repair invalid utf-8 in history events: %w", rerr)
	}
	// The repair only sees fields the 1.22 protos know about. When it finds
	// nothing to fix it returns no events, and carrying on would write an
	// empty blob over the original.
	if !changed || repaired == nil {
		return nil, fmt.Errorf("failed to deserialize history events: %w", err)
	}

	return repaired, nil
}

// withStartedTaskQueue returns ctx with the task queue of the run on it set
// from events, when they start with the run's started event. A queue alone
// names no run, so without a run on ctx, ctx is returned as it is.
func withStartedTaskQueue(ctx context.Context, events []*history.HistoryEvent) context.Context {
	r, ok := runFrom(ctx)
	if !ok || r.WorkflowID == "" || r.RunID == "" || len(events) == 0 {
		return ctx
	}

	tq := events[0].GetWorkflowExecutionStartedEventAttributes().GetTaskQueue().GetName()
	if tq == "" {
		return ctx
	}

	return withRun(ctx, RunRef{TaskQueue: tq})
}
