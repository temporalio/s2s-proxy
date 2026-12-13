package interceptor

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.temporal.io/api/common/v1"
	computepb "go.temporal.io/api/compute/v1"
	"go.temporal.io/api/failure/v1"
	"go.temporal.io/api/proxy"
	"go.temporal.io/proxy/pkg/codec"
	"go.temporal.io/server/common/primitives"
	"go.temporal.io/server/common/worker_versioning"
	adminproxy "go.temporal.io/server/proxy"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/temporalio/s2s-proxy/config"
)

type (
	// AdminEncryptor seals and opens the payloads in admin service traffic, which
	// carries replication. It is the admin counterpart of [Encryptor], with the
	// same vault and directions, but it walks admin messages with
	// [VisitAdminPayloads] and seals everything under
	// [config.ReplicationKeyNamespace]: admin messages do not name their
	// namespace, so there is nothing to key them by. They do carry namespace IDs,
	// per replication task, so with [AdminEncryptorConfig.Namespaces] payloads
	// are bound to the label of the namespace their task belongs to.
	//
	// Unary goes wherever a [grpc.UnaryClientInterceptor] is wanted and Stream
	// wherever a [grpc.StreamClientInterceptor] is.
	AdminEncryptor struct {
		Unary  grpc.UnaryClientInterceptor
		Stream grpc.StreamClientInterceptor
	}

	// AdminEncryptorConfig is everything [NewAdminEncryptor] needs. The embedded
	// EncryptorConfig means what it means for [NewEncryptor].
	AdminEncryptorConfig struct {
		EncryptorConfig
		// AllowOpaquePlaintext lets opaque data, such as HSM and CHASM state, cross
		// unsealed when sealing. Off, a message carrying any fails instead.
		AllowOpaquePlaintext bool
		// Observer hears about opaque data met while sealing. Optional.
		Observer OpaqueObserver
		// Namespaces resolves the namespace IDs admin messages carry to local
		// names, which Label then maps to the label payloads are bound to. Nil,
		// or a part of a message naming no ID, binds to the replication key's
		// name and compares nothing on open, which is also what a namespace that
		// fails to resolve gets unless StrictNamespaces is set.
		Namespaces NamespaceResolver
		// StrictNamespaces fails the payload, and so the call or stream message
		// carrying it, when its namespace ID does not resolve, instead of binding
		// it to the replication key's name. For a strict binding, under which
		// that fallback would be refused when read back.
		StrictNamespaces bool
		// NamespaceObserver hears about namespace IDs that failed to resolve,
		// whether the payload then failed or fell back. Optional.
		NamespaceObserver NamespaceObserver
		// VisitErrors hears about every unary call or stream failed because a
		// message could not be sealed or opened, with the full error, which the
		// caller of a unary call only gets a generic status for. Optional.
		VisitErrors VisitErrorObserver
		// Runs says which runs are Temporal system runs. Their payloads cross
		// readable in both directions, with the customer payloads nested inside
		// them sealed or opened like any other. A run that cannot be classified
		// fails the call or stream message carrying it. Nil treats every run as
		// a customer run.
		Runs RunClassifier
		// RunObserver hears about system run payloads passed and runs that
		// could not be classified. Optional.
		RunObserver RunObserver
	}

	// VisitErrorObserver hears about an admin call that failed because this
	// proxy could not seal or open one of its messages. Streams are told apart,
	// since whatever relays one already has the full error.
	VisitErrorObserver interface {
		VisitFailed(method string, err error)
		StreamVisitFailed(method string, err error)
	}

	// NamespaceResolver maps a namespace ID to the namespace's local name.
	NamespaceResolver interface {
		LocalName(ctx context.Context, id string) (string, error)
	}

	// NamespaceObserver hears about a namespace ID that failed to resolve, once
	// per payload it left unbound, which StrictNamespaces fails and otherwise
	// falls back to the replication key's name.
	NamespaceObserver interface {
		UnresolvedNamespace(id string, err error)
	}

	// RunClassifier says whether a workflow run is a Temporal system run, whose
	// payloads stay readable to the peer cluster's own server workers. sealing
	// says which direction asks: a run's task queue carried in a message being
	// opened came from the peer, so an answer decided from it must never decide
	// what is sealed.
	RunClassifier interface {
		SystemRun(ctx context.Context, r RunRef, sealing bool) (bool, error)
	}

	// RunObserver hears about run classification. SystemPassed is a system run's
	// payload left unsealed, SystemSealed one sealed whole because the proxy
	// does not list it as readable or cannot decode it, for reason,
	// RunNotFound a run the local cluster does not know, ClassifyFailed a
	// run that could not be classified, and NestedOpenSkipped a system run's payload passed on
	// unopened because the proxy could not see inside it, for reason. ns is
	// the run's namespace ID.
	RunObserver interface {
		SystemPassed(ns string)
		SystemSealed(ns, reason string)
		RunNotFound(ns string)
		ClassifyFailed(ns string, err error)
		NestedOpenSkipped(ns, reason string, err error)
	}

	// adminVisit is one direction's work over an admin message. A nil adminVisit
	// does nothing, which is what a direction with no vault work gets.
	adminVisit struct {
		payloads *proxy.VisitPayloadsOptions
		opaque   func(path string, data []byte) error
		// details visits the payloads in a gRPC error's details, through the
		// upstream interceptor that already knows which detail types hold them.
		details grpc.UnaryClientInterceptor
		// failures visits failures alongside payloads, before them when sealing
		// and after when opening. Nil means no failure work in this direction.
		failures      *proxy.VisitFailuresOptions
		failuresAfter bool
		// failureDetails visits the failures in a gRPC error's details. Nil when
		// failures is.
		failureDetails grpc.UnaryClientInterceptor
	}
)

// NewAdminEncryptor returns the [AdminEncryptor] cfg describes. It takes the
// same three shapes as [NewEncryptor]: a vault with Enabled seals and opens, a
// vault alone only opens, and no vault does nothing. Enabled with no vault is
// refused. EncodeFailures means what it means for [NewEncryptor], and is
// refused without Enabled.
func NewAdminEncryptor(cfg AdminEncryptorConfig) (*AdminEncryptor, error) {
	if cfg.Enabled && cfg.Vault == nil {
		return nil, errors.New("proxy: encryption requires a vault")
	}

	if cfg.EncodeFailures && !cfg.Enabled {
		return nil, errors.New("proxy: failure encoding requires encryption")
	}

	var seal, open *adminVisit
	if cfg.Vault != nil {
		bind := namespaceBinder(cfg.Namespaces, cfg.Label, cfg.StrictNamespaces, cfg.NamespaceObserver)
		enc := []codecOpt{replicationKey(cipherOpt(cfg.Vault, bind, cfg.Binding))}

		var err error
		restore := visitFailureOpts(restoreFailure)
		openPayloads := systemRuns(visitPayloads(enc, codec.Chain.Decode), restore, true, false, cfg.Runs, cfg.RunObserver, openSystem(cfg.RunObserver))
		if open, err = newAdminVisit(openPayloads, restore, true, openOpaque); err != nil {
			return nil, err
		}

		if cfg.Enabled {
			var encode *proxy.VisitFailuresOptions
			if cfg.EncodeFailures {
				encode = visitFailureOpts(encodeFailure)
			}

			sealed := alreadySealed(cfg.AlreadySealedEncodings)
			sealPayloads := systemRuns(visitPayloads(enc, sealUnlessSealed(sealed)), encode, false, true, cfg.Runs, cfg.RunObserver, sealSystem(sealed, cfg.RunObserver))
			if seal, err = newAdminVisit(sealPayloads, encode, false, sealOpaque(cfg.AllowOpaquePlaintext, cfg.Observer)); err != nil {
				return nil, err
			}
		}
	}

	req, resp := seal, open
	if cfg.Reverse {
		req, resp = open, seal
	}

	return &AdminEncryptor{Unary: adminUnary(req, resp, cfg.VisitErrors), Stream: adminStream(req, resp, cfg.VisitErrors)}, nil
}

// newAdminVisit returns the adminVisit doing payloads, failures, and opaque in
// that order, or the reverse when failuresAfter. Whatever any of them fails
// with is marked a [VisitError] where it happens, so it is known for one
// wherever it surfaces, the error details of a failed call included.
func newAdminVisit(
	payloads *proxy.VisitPayloadsOptions,
	failures *proxy.VisitFailuresOptions,
	failuresAfter bool,
	opaque func(string, []byte) error,
) (*adminVisit, error) {
	payloads, failures, opaque = markPayloads(payloads), markFailures(failures), markOpaque(opaque)

	details, err := proxy.NewPayloadVisitorInterceptor(proxy.PayloadVisitorInterceptorOptions{Inbound: payloads})
	if err != nil {
		return nil, fmt.Errorf("failed to create admin encryption interceptor: %w", err)
	}

	v := &adminVisit{payloads: payloads, opaque: opaque, details: details, failures: failures, failuresAfter: failuresAfter}
	if failures != nil {
		if v.failureDetails, err = proxy.NewFailureVisitorInterceptor(proxy.FailureVisitorInterceptorOptions{Inbound: failures}); err != nil {
			return nil, fmt.Errorf("failed to create admin failure encryption interceptor: %w", err)
		}
	}

	return v, nil
}

// systemPayload does one direction's work on a payload of a system run. inner
// is that direction's plain payload visit, for the payloads nested inside.
type systemPayload func(vctx *proxy.VisitPayloadsContext, inner AdminVisitOptions, p *common.Payload) (*common.Payload, error)

// systemRuns returns a copy of opts whose visitor classifies the run on the
// context, once per call, and hands each payload of a system run to system
// instead of the plain visitor. Payloads with no run on the context, and those
// of customer runs, get the plain visitor, and so do a system run's memo
// values under keys the server does not own on that run and the encoded
// attributes of its failures. When sealing, so does every other payload of a
// system run that systemReadable does not keep readable, which is sealed
// whole. Opening hands the rest to system as they are, since system opens
// whatever was sealed whole. With no runs, opts comes back as it is.
//
// failures, nil when this direction does no failure work, and failuresAfter
// are the direction's failure visit, which the customer failures nested in a
// system run's payload get along with the plain payload visitor.
//
// sealing is passed on to runs, so it knows which direction is asking.
//
// A run that cannot be classified fails the visit and is reported to obs: it
// is neither sealed nor passed on a guess, so the message fails and
// replication retries it.
func systemRuns(opts *proxy.VisitPayloadsOptions, failures *proxy.VisitFailuresOptions, failuresAfter, sealing bool, runs RunClassifier, obs RunObserver, system systemPayload) *proxy.VisitPayloadsOptions {
	if opts == nil || runs == nil {
		return opts
	}

	// The nested payloads get the plain visitor, never this one: they belong to
	// the customer, whatever run carries them.
	inner := AdminVisitOptions{PayloadOptions: opts, FailureOptions: failures, FailuresAfter: failuresAfter}
	wrapped := *opts
	wrapped.ContextHook = memoContextHook(opts.ContextHook)
	wrapped.Visitor = func(vctx *proxy.VisitPayloadsContext, ps []*common.Payload) ([]*common.Payload, error) {
		run, ok := runFrom(vctx)
		if !ok || len(ps) == 0 {
			return opts.Visitor(vctx, ps)
		}

		isSystem, err := runs.SystemRun(vctx, run, sealing)
		if err != nil {
			if obs != nil {
				obs.ClassifyFailed(run.NamespaceID, err)
			}

			return nil, fmt.Errorf("failed to classify run %q of workflow %q in namespace ID %q: %w", run.RunID, run.WorkflowID, run.NamespaceID, err)
		}
		if !isSystem {
			return opts.Visitor(vctx, ps)
		}

		out := make([]*common.Payload, len(ps))
		for i, p := range ps {
			switch {
			case customerMemo(vctx, p) || failureText(vctx, p):
				out[i], err = visitOne(opts, vctx, p)
			case !sealing:
				out[i], err = system(vctx, inner, p)
			default:
				if readable, reason := systemReadable(vctx, p); readable {
					out[i], err = system(vctx, inner, p)
				} else {
					if obs != nil {
						run, _ := runFrom(vctx)
						obs.SystemSealed(run.NamespaceID, reason)
					}
					out[i], err = visitOne(opts, vctx, p)
				}
			}
			if err != nil {
				return nil, err
			}
		}

		return out, nil
	}

	return &wrapped
}

// Memo keys Temporal's own server writes on its system workflows and reads
// back, so they stay readable, each only on the kind of run that writes it. In
// server v1.32.0:
//
//   - ScheduleInfo: written by the scheduler (service/worker/scheduler
//     workflow.go) and CreateSchedule (service/frontend workflow_handler.go),
//     read by ListSchedules and DescribeSchedule.
//   - batch_operation_*: written by StartBatchOperation and the batcher
//     (service/worker/batcher workflow.go), read by DescribeBatchOperation and
//     ListBatchOperations.
//   - WorkerDeploymentMemo: written by the worker deployment workflow
//     (service/worker/workerdeployment workflow.go), read by
//     ListWorkerDeployments.
const (
	scheduleMemoKey   = "ScheduleInfo"
	deploymentMemoKey = "WorkerDeploymentMemo"
	// reservedWorkflowIDPrefix starts the ID of every system workflow the
	// server names itself.
	reservedWorkflowIDPrefix = "temporal-sys-"
)

var (
	batchMemoKeys = map[string]bool{
		"batch_operation_type":             true,
		"batch_operation_reason":           true,
		"batch_operation_stats":            true,
		"batch_operation_visibility_query": true,
		"batch_operation_executions":       true,
	}
	// deploymentWorkflowIDPrefix starts a worker deployment workflow's ID. It
	// does not start a deployment version workflow's, whose prefix carries
	// "-version" before the delimiter.
	deploymentWorkflowIDPrefix = worker_versioning.WorkerDeploymentWorkflowIDPrefix + worker_versioning.WorkerDeploymentVersionDelimiter
)

// serverMemoKey reports whether key is a memo key the server writes on the
// system run of workflow wf, the only kind of run it stays readable on. The
// server names its scheduler and worker deployment workflows, under
// reserved prefixes, so their keys are scoped by ID. A batch run's ID is the
// caller's job ID, which nothing restricts, so batch keys are only told apart
// by elimination: they stay readable on a system run whose ID has no reserved
// prefix, which in v1.32.0 only a batch run can be. A batch whose job ID has
// one has its batch keys sealed. Anything else, a run with no ID included, is
// sealed.
func serverMemoKey(wf, key string) bool {
	switch {
	case strings.HasPrefix(wf, primitives.ScheduleWorkflowIDPrefix):
		return key == scheduleMemoKey
	case strings.HasPrefix(wf, deploymentWorkflowIDPrefix):
		return key == deploymentMemoKey
	case wf == "" || strings.HasPrefix(wf, reservedWorkflowIDPrefix):
		return false
	default:
		return batchMemoKeys[key]
	}
}

// customerMemo reports whether p is a memo value of a key the server does not
// own on the run on vctx. A schedule's memo, for one, is whatever the
// customer gave it.
func customerMemo(vctx *proxy.VisitPayloadsContext, p *common.Payload) bool {
	key, ok := memoKeyOf(vctx, p)
	if !ok {
		return false
	}
	run, _ := runFrom(vctx)

	return !serverMemoKey(run.WorkflowID, key)
}

// failureText reports whether p is the encoded attributes of the failure on
// vctx. They hold the failure's message and stack trace, whether encodeFailure
// or an SDK put them there, so a system run's are sealed and opened like a
// customer run's: left readable they would carry the text across.
func failureText(vctx *proxy.VisitPayloadsContext, p *common.Payload) bool {
	f, ok := vctx.Parent.(*failure.Failure)

	return ok && f.GetEncodedAttributes() == p
}

// visitOne runs opts' visitor over p alone.
func visitOne(opts *proxy.VisitPayloadsOptions, vctx *proxy.VisitPayloadsContext, p *common.Payload) (*common.Payload, error) {
	out, err := opts.Visitor(vctx, []*common.Payload{p})
	if err != nil {
		return nil, err
	}
	if len(out) != 1 {
		return nil, fmt.Errorf("payload visitor returned %d payloads for a single payload, want 1", len(out))
	}

	return out[0], nil
}

// sealSystem leaves a system run's payload readable and seals the payloads
// nested inside it, reporting each one passed to obs. A payload sealed already
// is left alone, as the plain visitor would. A payload wrapper is kept
// readable, and each payload it holds that is not readable where the wrapper
// sits is sealed whole inside it.
func sealSystem(sealed func(*common.Payload) bool, obs RunObserver) systemPayload {
	return func(vctx *proxy.VisitPayloadsContext, inner AdminVisitOptions, p *common.Payload) (*common.Payload, error) {
		if sealed(p) {
			return p, nil
		}

		run, _ := runFrom(vctx)
		if obs != nil {
			inner.sealedWhole = func(_ *common.Payload, reason string) { obs.SystemSealed(run.NamespaceID, reason) }
		}

		out, err := visitNested(vctx, p, leaveServerRead(inner), readableAt(vctx))
		if err != nil {
			return nil, err
		}

		// A malformed wrapper or an undecodable listed type is sealed whole,
		// which is no payload passed.
		if obs != nil && !sealed(out) {
			obs.SystemPassed(run.NamespaceID)
		}

		return out, nil
	}
}

// leaveServerRead returns a copy of opts whose visitor leaves alone the
// payloads nested in a system run that the server itself reads: a serverless
// compute provider's and scaler's details, which the API says to encode with
// the SDK's default converter so the server understands them (server v1.32.0
// service/worker/workerdeployment compute_util.go). Only sealing needs it:
// opening such a payload, sealed whole by an older proxy, is what the server
// needs too.
func leaveServerRead(opts AdminVisitOptions) AdminVisitOptions {
	payloadOpts := *opts.PayloadOptions
	visitor := payloadOpts.Visitor
	payloadOpts.Visitor = func(vctx *proxy.VisitPayloadsContext, in []*common.Payload) ([]*common.Payload, error) {
		if len(in) == 1 && serverReadDetails(vctx.Parent, in[0]) {
			return in, nil
		}

		return visitor(vctx, in)
	}
	opts.PayloadOptions = &payloadOpts

	return opts
}

// serverReadDetails reports whether p is the details field of parent, a
// compute provider or scaler.
func serverReadDetails(parent proto.Message, p *common.Payload) bool {
	switch m := parent.(type) {
	case *computepb.ComputeProvider:
		return m.GetDetails() == p
	case *computepb.ComputeScaler:
		return m.GetDetails() == p
	default:
		return false
	}
}

// openSystem opens the payloads nested inside a system run's payload. One
// sealed whole, as it was before system runs were told apart, is opened first.
// A payload the proxy cannot see inside, such as one of a message type newer
// than its protos, is passed on as it is and reported to obs: opening keeps
// nothing secret, so failing the message would only stall replication.
func openSystem(obs RunObserver) systemPayload {
	return func(vctx *proxy.VisitPayloadsContext, inner AdminVisitOptions, p *common.Payload) (*common.Payload, error) {
		if isSealed(p) {
			opened, err := inner.PayloadOptions.Visitor(vctx, []*common.Payload{p})
			if err != nil {
				return nil, err
			}
			if len(opened) != 1 {
				return nil, fmt.Errorf("payload visitor returned %d payloads for a single payload, want 1", len(opened))
			}
			p = opened[0]
		}

		out, err := visitNested(vctx, p, inner, nil)
		var skipped *nestedDecodeError
		if errors.As(err, &skipped) {
			if obs != nil {
				run, _ := runFrom(vctx)
				obs.NestedOpenSkipped(run.NamespaceID, skipped.reason, err)
			}

			return p, nil
		}

		return out, err
	}
}

// executionNamer is a request that names the workflow run it is about.
type executionNamer interface {
	GetExecution() *common.WorkflowExecution
}

// adminUnary seals or opens the request on its way out and the reply, or the
// error's details, on the way back. A failed visit on the way out returns
// before anything is sent.
//
// A request naming a namespace by ID scopes both visits to it, since replies
// such as raw history carry payloads but no ID of their own. IDs deeper in
// either message still take precedence for the parts they cover. A request
// that names a namespace ID and a workflow and run scopes them to that run the
// same way.
//
// A failed visit is reported to obs in full, then returned as its
// [VisitError], so the caller gets the generic status.
func adminUnary(req, resp *adminVisit, obs VisitErrorObserver) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, request, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		var run RunRef
		if named, ok := request.(interface{ GetNamespaceId() string }); ok {
			if id := named.GetNamespaceId(); id != "" {
				ctx = adminproxy.WithNamespaceID(ctx, id)
				run.NamespaceID = id
			}
		}

		// A run needs its namespace ID. ImportWorkflowExecution names its
		// execution but its namespace only by name, so it gets no run.
		if executed, ok := request.(executionNamer); ok && run.NamespaceID != "" {
			exec := executed.GetExecution()
			if exec.GetWorkflowId() != "" && exec.GetRunId() != "" {
				run.WorkflowID, run.RunID = exec.GetWorkflowId(), exec.GetRunId()
				ctx = withRun(ctx, run)
			}
		}

		failed := func(err error) error {
			visitErr, ok := asVisitError(err)
			if !ok {
				return err
			}
			if obs != nil {
				obs.VisitFailed(method, err)
			}

			return visitErr
		}

		if err := req.visit(ctx, request); err != nil {
			return failed(err)
		}

		if err := invoker(ctx, method, request, reply, cc, opts...); err != nil {
			return failed(resp.visitError(ctx, err))
		}

		return failed(resp.visit(ctx, reply))
	}
}

// adminStream wraps each stream so SendMsg runs the request direction and
// RecvMsg the response direction, one message at a time. With nothing to do in
// either direction the stream is returned as it is. A failed visit is reported
// to obs.
func adminStream(req, resp *adminVisit, obs VisitErrorObserver) grpc.StreamClientInterceptor {
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		failed := func(err error) error {
			if _, ok := asVisitError(err); ok && obs != nil {
				obs.StreamVisitFailed(method, err)
			}

			return err
		}

		cs, err := streamer(ctx, desc, cc, method, opts...)
		if err != nil {
			return nil, failed(resp.visitError(ctx, err))
		}

		if req == nil && resp == nil {
			return cs, nil
		}

		return &adminClientStream{ClientStream: cs, ctx: ctx, send: req, recv: resp, failed: failed}, nil
	}
}

// adminClientStream visits every message crossing a stream. A failed visit is
// returned from SendMsg or RecvMsg like any stream error, which ends the
// stream for the caller; the message is never sent or handed over.
type adminClientStream struct {
	grpc.ClientStream
	ctx        context.Context
	send, recv *adminVisit
	// failed reports err if it is a failed visit, and returns it.
	failed func(err error) error
}

func (s *adminClientStream) SendMsg(m any) error {
	if err := s.send.visit(s.ctx, m); err != nil {
		return s.failed(surface(err))
	}

	return s.ClientStream.SendMsg(m)
}

func (s *adminClientStream) RecvMsg(m any) error {
	if err := s.ClientStream.RecvMsg(m); err != nil {
		return s.failed(surface(s.recv.visitError(s.ctx, err)))
	}

	return s.failed(surface(s.recv.visit(s.ctx, m)))
}

// VisitError is a message this proxy failed to seal or open, as opposed to an
// error from the call or stream carrying it. Something relaying a stream can
// tell the two apart with errors.As, and pass this one on.
//
// Error and Unwrap give the cause in full, for logging. GRPCStatus does not:
// whatever receives the status may be the peer, and the cause can name keys
// and namespaces, or carry codes from the systems behind them, such as the
// local frontend or a KMS. So it is always Internal, with a generic message.
type VisitError struct {
	err error
}

func (e *VisitError) Error() string { return e.err.Error() }

func (e *VisitError) Unwrap() error { return e.err }

func (e *VisitError) GRPCStatus() *status.Status {
	return status.New(codes.Internal, "s2s-proxy could not seal or open a replication message; see its logs")
}

// asVisitError returns the VisitError err is or wraps, if any.
func asVisitError(err error) (*VisitError, bool) {
	var visitErr *VisitError
	if !errors.As(err, &visitErr) {
		return nil, false
	}

	return visitErr, true
}

// surface returns the VisitError err wraps in its place, and any other err as
// it is. gRPC builds a status from the outermost error, taking a wrapped
// status's code but the wrapper's text, which would put the cause back in front
// of the caller.
func surface(err error) error {
	if visitErr, ok := asVisitError(err); ok {
		return visitErr
	}

	return err
}

// markVisitError returns err as a VisitError, unless it is nil or already one.
func markVisitError(err error) error {
	if _, ok := asVisitError(err); err == nil || ok {
		return err
	}

	return &VisitError{err: err}
}

// markPayloads returns a copy of opts whose visitor marks its errors.
func markPayloads(opts *proxy.VisitPayloadsOptions) *proxy.VisitPayloadsOptions {
	if opts == nil {
		return nil
	}

	marked, visitor := *opts, opts.Visitor
	marked.Visitor = func(ctx *proxy.VisitPayloadsContext, ps []*common.Payload) ([]*common.Payload, error) {
		out, err := visitor(ctx, ps)
		return out, markVisitError(err)
	}

	return &marked
}

// markFailures returns a copy of opts whose visitor marks its errors.
func markFailures(opts *proxy.VisitFailuresOptions) *proxy.VisitFailuresOptions {
	if opts == nil {
		return nil
	}

	marked, visitor := *opts, opts.Visitor
	marked.Visitor = func(ctx *proxy.VisitFailuresContext, f *failure.Failure) error {
		return markVisitError(visitor(ctx, f))
	}

	return &marked
}

// markOpaque returns opaque marking its errors.
func markOpaque(opaque func(string, []byte) error) func(string, []byte) error {
	return func(path string, data []byte) error {
		return markVisitError(opaque(path, data))
	}
}

// visit runs v over m when m is a proto message.
func (v *adminVisit) visit(ctx context.Context, m any) error {
	msg, ok := m.(proto.Message)
	if v == nil || !ok {
		return nil
	}

	return VisitAdminPayloads(ctx, msg, AdminVisitOptions{
		PayloadOptions: v.payloads,
		FailureOptions: v.failures,
		FailuresAfter:  v.failuresAfter,
		Opaque:         v.opaque,
	})
}

// visitError runs v over the payloads and failures in err's gRPC status
// details, in the same order as visit. An error that is not a status, io.EOF
// above all, comes back as it is.
func (v *adminVisit) visitError(ctx context.Context, err error) error {
	if v == nil {
		return err
	}

	run := func(i grpc.UnaryClientInterceptor, err error) error {
		// A visit that already failed is not the call's error to visit: its
		// status is the generic one, and building a new error from that would
		// lose the VisitError, and the cause with it.
		if _, failed := asVisitError(err); i == nil || failed {
			return err
		}

		return i(ctx, "", nil, nil, nil,
			func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error { return err })
	}

	if v.failuresAfter {
		return run(v.failureDetails, run(v.details, err))
	}

	return run(v.details, run(v.failureDetails, err))
}

// replicationKey seals and opens through opt under the replication key,
// whatever namespace the context names: admin traffic is keyed by it alone. The
// context's namespace is left for the binder, which may bind by it.
func replicationKey(opt codecOpt) codecOpt {
	return func(ctx context.Context, _ string) codec.Option {
		return opt(ctx, config.ReplicationKeyNamespace)
	}
}

// namespaceBinder binds each payload to label(name), name being the local name
// of the namespace the payload belongs to, or to the key namespace, the
// replication key's name, when that is unknown or there are no names. A nil
// label leaves the local name as the label.
//
// The namespace is the ID on the context, set for the task or request carrying
// the payload and resolved through names, or else the local name a server
// interceptor stamped for a request naming one. An ID names cannot resolve is
// reported to obs, then fails the payload when strict, and otherwise falls back
// to the key namespace.
func namespaceBinder(names NamespaceResolver, label func(string) string, strict bool, obs NamespaceObserver) binder {
	if names == nil {
		return nil
	}

	bound := func(local string) binding {
		if label == nil {
			return binding{label: local, check: true, ns: local}
		}

		return binding{label: label(local), check: true, ns: local}
	}

	return func(ctx context.Context, ns string) (binding, error) {
		id, ok := adminproxy.NamespaceIDFromContext(ctx)
		if !ok || id == "" {
			if stamped, _ := ctx.Value(NamespaceKey).(string); stamped != "" {
				return bound(stamped), nil
			}

			return binding{ns: ns}, nil
		}

		local, err := names.LocalName(ctx, id)
		if err != nil {
			if obs != nil {
				obs.UnresolvedNamespace(id, err)
			}
			if strict {
				return binding{}, fmt.Errorf("failed to resolve namespace ID %q: %w", id, err)
			}

			return binding{ns: ns}, nil
		}

		return bound(local), nil
	}
}
