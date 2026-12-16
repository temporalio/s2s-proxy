package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.temporal.io/server/common/log"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

const (
	adminServicePackage protoreflect.FullName = "temporal.server.api.adminservice.v1"
	publicAPIPrefix                           = "temporal.api."
	payloadMessage      protoreflect.FullName = "temporal.api.common.v1.Payload"
	payloadsMessage     protoreflect.FullName = "temporal.api.common.v1.Payloads"
	dataBlobMessage     protoreflect.FullName = "temporal.api.common.v1.DataBlob"
	anyMessage          protoreflect.FullName = "google.protobuf.Any"
)

type (
	// payloadTables classifies everything the payload walk cannot see through by
	// itself. Every bytes, DataBlob, or Any field reachable from an admin message
	// must appear in exactly one table, and every entry must match something.
	payloadTables struct {
		// EventBlobs are DataBlob fields holding serialized history events.
		EventBlobs map[protoreflect.FullName]bool
		// RunHistoryBlobs are the EventBlobs entries holding the history of the
		// run their scope names, as opposed to a continue-as-new run's events
		// (visited under the parent's run) or events reapplied from elsewhere. A
		// started event at the head of one is that run's start, so
		// visitRunHistoryBlob reads the run's task queue from it. A field left
		// out only costs a lookup.
		RunHistoryBlobs map[protoreflect.FullName]bool
		// HeartbeatDetails are Payloads fields holding an activity's heartbeat
		// details. They reach the payload visitor as a bare Payloads, so the
		// generated code tags them on the context with withHeartbeatDetails.
		HeartbeatDetails map[protoreflect.FullName]bool
		// Opaque are fields whose contents the proxy cannot decode. Non-empty ones
		// are reported to AdminVisitOptions.Opaque.
		Opaque map[protoreflect.FullName]bool
		// Helpers maps a message the generated code cannot walk, because it recurses
		// or its fields only make sense together, to the hand-written helper that
		// walks it.
		Helpers map[protoreflect.FullName]payloadHelper
		// Ignored maps a field that cannot hold payloads to the reason why.
		Ignored map[protoreflect.FullName]string
		// DecodeTargets are messages a helper decodes out of a blob and hands back
		// to visitAdminPayloads, so they are walked as roots alongside the admin
		// messages.
		DecodeTargets []protoreflect.FullName
		// NestedPackages are the server packages whose messages system workflows
		// pass to each other as payloads. visitNested decodes those payloads, so
		// every message in them that can hold a payload is walked as a root, and
		// their names are emitted as nestedRoots.
		NestedPackages []protoreflect.FullName
		// NamespaceIDs maps a message whose namespace ID is nested to the dotted
		// path of the field holding it. Messages with a namespace_id field of their
		// own need no entry. Either way, everything below the message is visited
		// with that ID on its context.
		NamespaceIDs map[protoreflect.FullName]string
		// RunIDs maps a message whose workflow and run IDs are nested to the
		// dotted paths of the fields holding them. Messages with workflow_id and
		// run_id fields of their own and a namespace ID need no entry. Either way,
		// everything below the message is visited with that run on its context.
		// An entry's message must have a namespace ID too.
		RunIDs map[protoreflect.FullName]runIDPaths
	}

	// runIDPaths holds the dotted paths of a run's string fields. TaskQueue is
	// optional.
	runIDPaths struct {
		Workflow  string
		Run       string
		TaskQueue string
	}

	// runGetters holds the getter chains reading a run's fields. taskQueue is
	// empty when the message carries none.
	runGetters struct {
		workflow  string
		run       string
		taskQueue string
	}

	// payloadHelper names the hand-written function that walks a message, and
	// every field it reads. Any other field of that message, or of a message
	// reached through a handled field, must be inert, because the helper never
	// looks at it.
	payloadHelper struct {
		Name    string
		Handles []protoreflect.FullName
	}

	// payloadClassifier decides what the payloads target does at each node of the
	// walk and remembers which table entries it used.
	payloadClassifier struct {
		tables payloadTables
		used   map[protoreflect.FullName]bool
		reach  map[protoreflect.FullName]bool
		// inertMemo caches isInert answers that did not depend on a cycle.
		inertMemo map[protoreflect.FullName]bool
		// nsGetters holds the getter chain reading each NamespaceIDs entry's ID.
		nsGetters map[protoreflect.FullName]string
		// runGetters holds the getter chains reading each RunIDs entry's run.
		runGetters map[protoreflect.FullName]runGetters
	}
)

var adminPayloadTables = payloadTables{
	EventBlobs: map[protoreflect.FullName]bool{
		"temporal.server.api.replication.v1.HistoryTaskAttributes.events":                              true,
		"temporal.server.api.replication.v1.HistoryTaskAttributes.new_run_events":                      true,
		"temporal.server.api.replication.v1.HistoryTaskAttributes.events_batches":                      true,
		"temporal.server.api.replication.v1.BackfillHistoryTaskAttributes.event_batches":               true,
		"temporal.server.api.replication.v1.NewRunInfo.event_batch":                                    true,
		"temporal.server.api.replication.v1.VersionedTransitionArtifact.event_batches":                 true,
		"temporal.server.api.adminservice.v1.GetWorkflowExecutionRawHistoryV2Response.history_batches": true,
		"temporal.server.api.adminservice.v1.GetWorkflowExecutionRawHistoryResponse.history_batches":   true,
		"temporal.server.api.adminservice.v1.ReapplyEventsRequest.events":                              true,
		"temporal.server.api.adminservice.v1.ImportWorkflowExecutionRequest.history_batches":           true,
	},
	RunHistoryBlobs: map[protoreflect.FullName]bool{
		"temporal.server.api.replication.v1.HistoryTaskAttributes.events":                              true,
		"temporal.server.api.replication.v1.HistoryTaskAttributes.events_batches":                      true,
		"temporal.server.api.replication.v1.BackfillHistoryTaskAttributes.event_batches":               true,
		"temporal.server.api.replication.v1.VersionedTransitionArtifact.event_batches":                 true,
		"temporal.server.api.adminservice.v1.GetWorkflowExecutionRawHistoryV2Response.history_batches": true,
		"temporal.server.api.adminservice.v1.GetWorkflowExecutionRawHistoryResponse.history_batches":   true,
		"temporal.server.api.adminservice.v1.ImportWorkflowExecutionRequest.history_batches":           true,
	},
	HeartbeatDetails: map[protoreflect.FullName]bool{
		"temporal.server.api.replication.v1.SyncActivityTaskAttributes.details":  true,
		"temporal.server.api.persistence.v1.ActivityInfo.last_heartbeat_details": true,
	},
	Opaque: map[protoreflect.FullName]bool{
		// CHASM component state. The server decodes it, so it cannot be sealed
		// whole, and decoding it here needs the server's component registry.
		"temporal.server.api.persistence.v1.ChasmNode.data": true,
		// Documented as the future home of every task attribute.
		"temporal.server.api.replication.v1.ReplicationTask.data": true,
		// Serialized mutable state, handed back and forth between import calls.
		"temporal.server.api.adminservice.v1.ImportWorkflowExecutionRequest.token":  true,
		"temporal.server.api.adminservice.v1.ImportWorkflowExecutionResponse.token": true,
		// HSM node data in a mutation, the same thing StateMachineNode.data holds.
		"temporal.server.api.persistence.v1.WorkflowMutableStateMutation.StateMachineNodeMutation.data": true,
		// HSM and CHASM task data. CHASM types come from the server's component
		// registry, which the proxy does not have.
		"temporal.server.api.persistence.v1.StateMachineTaskInfo.data":          true,
		"temporal.server.api.persistence.v1.ChasmComponentAttributes.Task.data": true,
		"temporal.server.api.persistence.v1.ChasmTaskInfo.data":                 true,
		// A serialized history task. Its category, which says what it decodes to,
		// is on the GetDLQTasksRequest, and the response is visited on its own.
		"temporal.server.api.common.v1.HistoryTask.blob": true,
	},
	Helpers: map[protoreflect.FullName]payloadHelper{
		// A serialized history task, which decodes to one of DecodeTargets
		// depending on its category.
		"temporal.server.api.adminservice.v1.AddTasksRequest.Task": {
			Name: "visitAddTasksRequestTask",
			Handles: []protoreflect.FullName{
				"temporal.server.api.adminservice.v1.AddTasksRequest.Task.blob",
			},
		},
		// HSM nodes nest through children; every node's data is opaque.
		"temporal.server.api.persistence.v1.StateMachineNode": {
			Name: "visitStateMachineNode",
			Handles: []protoreflect.FullName{
				"temporal.server.api.persistence.v1.StateMachineNode.data",
				"temporal.server.api.persistence.v1.StateMachineNode.children",
				"temporal.server.api.persistence.v1.StateMachineMap.machines_by_id",
			},
		},
	},
	Ignored: map[protoreflect.FullName]string{
		"temporal.server.api.adminservice.v1.CancelDLQJobRequest.job_token":                            "DLQ job cursor",
		"temporal.server.api.adminservice.v1.DescribeDLQJobRequest.job_token":                          "DLQ job cursor",
		"temporal.server.api.adminservice.v1.MergeDLQTasksResponse.job_token":                          "DLQ job cursor",
		"temporal.server.api.adminservice.v1.PurgeDLQTasksResponse.job_token":                          "DLQ job cursor",
		"temporal.server.api.adminservice.v1.GetDLQMessagesRequest.next_page_token":                    "pagination cursor",
		"temporal.server.api.adminservice.v1.GetDLQMessagesResponse.next_page_token":                   "pagination cursor",
		"temporal.server.api.adminservice.v1.GetDLQTasksRequest.next_page_token":                       "pagination cursor",
		"temporal.server.api.adminservice.v1.GetDLQTasksResponse.next_page_token":                      "pagination cursor",
		"temporal.server.api.adminservice.v1.GetTaskQueueTasksRequest.next_page_token":                 "pagination cursor",
		"temporal.server.api.adminservice.v1.GetTaskQueueTasksResponse.next_page_token":                "pagination cursor",
		"temporal.server.api.adminservice.v1.GetWorkflowExecutionRawHistoryRequest.next_page_token":    "pagination cursor",
		"temporal.server.api.adminservice.v1.GetWorkflowExecutionRawHistoryResponse.next_page_token":   "pagination cursor",
		"temporal.server.api.adminservice.v1.GetWorkflowExecutionRawHistoryV2Request.next_page_token":  "pagination cursor",
		"temporal.server.api.adminservice.v1.GetWorkflowExecutionRawHistoryV2Response.next_page_token": "pagination cursor",
		"temporal.server.api.adminservice.v1.ListClusterMembersRequest.next_page_token":                "pagination cursor",
		"temporal.server.api.adminservice.v1.ListClusterMembersResponse.next_page_token":               "pagination cursor",
		"temporal.server.api.adminservice.v1.ListClustersRequest.next_page_token":                      "pagination cursor",
		"temporal.server.api.adminservice.v1.ListClustersResponse.next_page_token":                     "pagination cursor",
		"temporal.server.api.adminservice.v1.ListHistoryTasksRequest.next_page_token":                  "pagination cursor",
		"temporal.server.api.adminservice.v1.ListHistoryTasksResponse.next_page_token":                 "pagination cursor",
		"temporal.server.api.adminservice.v1.ListQueuesRequest.next_page_token":                        "pagination cursor",
		"temporal.server.api.adminservice.v1.ListQueuesResponse.next_page_token":                       "pagination cursor",
		"temporal.server.api.adminservice.v1.MergeDLQMessagesRequest.next_page_token":                  "pagination cursor",
		"temporal.server.api.adminservice.v1.MergeDLQMessagesResponse.next_page_token":                 "pagination cursor",
		"temporal.server.api.history.v1.VersionHistory.branch_token":                                   "serialized history branch IDs",
		"temporal.server.api.persistence.v1.ReplicationTaskInfo.branch_token":                          "serialized history branch IDs",
		"temporal.server.api.persistence.v1.ReplicationTaskInfo.new_run_branch_token":                  "serialized history branch IDs",
		"temporal.server.api.persistence.v1.TimerTaskInfo.branch_token":                                "serialized history branch IDs",
		"temporal.server.api.persistence.v1.Checksum.value":                                            "mutable state checksum",
		"temporal.server.api.persistence.v1.TaskInfo.component_ref":                                    "serialized CHASM component reference (IDs and a path)",
		"temporal.server.api.taskqueue.v1.PartitionScaleInfo.backlog_counts":                           "packed per-partition counters",
	},
	NamespaceIDs: map[protoreflect.FullName]string{
		// Activities, buffered events, and CHASM nodes sit beside the execution
		// info, not under it, in both the full state and a mutation of it.
		"temporal.server.api.persistence.v1.WorkflowMutableState":         "execution_info.namespace_id",
		"temporal.server.api.persistence.v1.WorkflowMutableStateMutation": "execution_info.namespace_id",
	},
	RunIDs: map[protoreflect.FullName]runIDPaths{
		// The same parts the namespace ID covers, for the same reason.
		"temporal.server.api.persistence.v1.WorkflowMutableState":         {Workflow: "execution_info.workflow_id", Run: "execution_state.run_id", TaskQueue: "execution_info.task_queue"},
		"temporal.server.api.persistence.v1.WorkflowMutableStateMutation": {Workflow: "execution_info.workflow_id", Run: "execution_state.run_id", TaskQueue: "execution_info.task_queue"},
	},
	// What a serialized history task decodes to, one per persisted category.
	DecodeTargets: []protoreflect.FullName{
		"temporal.server.api.persistence.v1.ArchivalTaskInfo",
		"temporal.server.api.persistence.v1.OutboundTaskInfo",
		"temporal.server.api.persistence.v1.ReplicationTaskInfo",
		"temporal.server.api.persistence.v1.TimerTaskInfo",
		"temporal.server.api.persistence.v1.TransferTaskInfo",
		"temporal.server.api.persistence.v1.VisibilityTaskInfo",
	},
	// What the batcher, scheduler, and worker deployment workflows pass as
	// inputs, signals, queries, updates, and activity arguments and results.
	NestedPackages: []protoreflect.FullName{
		"temporal.server.api.batch.v1",
		"temporal.server.api.deployment.v1",
		"temporal.server.api.schedule.v1",
	},
}

// buildPayloads returns an emitter for visitAdminPayloads, or every
// classification problem found on the way.
func buildPayloads(logger log.Logger, tables payloadTables) (*Emitter, error) {
	c, err := newPayloadClassifier(tables)
	if err != nil {
		return nil, err
	}

	e := NewEmitter(logger, CurrentVersion)
	e.SetPackageName("interceptor")
	e.SetFunctionSignature("func visitAdminPayloads(ctx context.Context, vAny any, opts AdminVisitOptions) error")
	e.SetFunctionTrailer("return nil")
	e.AddImport("context")

	e.AddScopedHandler(c.isPublicMessage, true, func(v string, path VisitPath) string {
		ctx := "ctx"
		if c.heartbeatField(path) != "" {
			ctx = "withHeartbeatDetails(ctx)"
		}
		return returnOnErr(fmt.Sprintf("visitMessage(%s, opts, %s)", ctx, v))
	})
	e.AddScopedHandler(c.isServerPayload, true, func(v string, path VisitPath) string {
		call := returnOnErr(fmt.Sprintf("visitPayloadInPlace(ctx, opts, %s)", v))
		if isSearchAttributes(path) {
			return fmt.Sprintf("if !opts.PayloadOptions.SkipSearchAttributes {\n%s\n}", call)
		}
		return call
	})
	e.AddScopedHandler(c.isEventBlob, true, func(v string, path VisitPath) string {
		visit := "visitEventBlob"
		if f, ok := path[len(path)-1].AsField(); ok && c.tables.RunHistoryBlobs[f.FullName()] {
			visit = "visitRunHistoryBlob"
		}
		return returnOnErr(fmt.Sprintf("%s(ctx, opts, %s)", visit, v))
	})
	// Opaque data is never sealed, so it needs no namespace.
	e.AddHandler(c.isOpaque, true, func(v string, path VisitPath) string {
		data := v + ".GetData()"
		if f, _ := path[len(path)-1].AsField(); f.Kind() == protoreflect.BytesKind {
			data = v
		}
		return returnOnErr(fmt.Sprintf("visitOpaque(opts, %q, %s)", path.String(), data))
	})
	e.AddScopedHandler(c.isHelper, true, func(v string, path VisitPath) string {
		md, _ := path[len(path)-1].AsMessage()
		return returnOnErr(fmt.Sprintf("%s(ctx, opts, %q, %s)", tables.Helpers[md.FullName()].Name, path.String(), v))
	})
	e.SetCheck(c.check)
	e.SetScope(c.scope)

	protoregistry.GlobalTypes.RangeMessages(func(mt protoreflect.MessageType) bool {
		if mt.Descriptor().ParentFile().Package() == adminServicePackage {
			e.Visit(mt)
		}
		return true
	})

	var errs []error
	for _, name := range tables.DecodeTargets {
		mt, err := protoregistry.GlobalTypes.FindMessageByName(name)
		if err != nil {
			errs = append(errs, fmt.Errorf("decode target %s: %w", name, err))
			continue
		}
		e.Visit(mt)
	}

	nested := map[protoreflect.FullName]bool{}
	for _, pkg := range tables.NestedPackages {
		nested[pkg] = false
	}
	var roots []string
	protoregistry.GlobalTypes.RangeMessages(func(mt protoreflect.MessageType) bool {
		md := mt.Descriptor()
		if _, ok := nested[md.ParentFile().Package()]; ok {
			nested[md.ParentFile().Package()] = true
			if c.canReachPayload(md) {
				e.Visit(mt)
				roots = append(roots, string(md.FullName()))
			}
		}
		return true
	})
	for pkg, found := range nested {
		if !found {
			errs = append(errs, fmt.Errorf("nested package %s: no registered messages", pkg))
		}
	}
	e.AddDeclaration(nestedDeclarations(tables.NestedPackages, roots))

	if err := errors.Join(append(errs, e.Err(), c.unused(), c.checkHelpers())...); err != nil {
		return nil, err
	}

	return e, nil
}

// nestedDeclarations returns the code declaring nestedPackages and
// nestedRoots, the payload-carrying messages of those packages that
// visitAdminPayloads walks as roots.
func nestedDeclarations(pkgs []protoreflect.FullName, roots []string) string {
	slices.Sort(roots)
	var b strings.Builder
	b.WriteString("// nestedPackages are the server packages whose messages system workflows\n")
	b.WriteString("// pass as payloads.\n")
	b.WriteString("var nestedPackages = []string{\n")
	for _, p := range slices.Sorted(slices.Values(pkgs)) {
		fmt.Fprintf(&b, "%q,\n", p)
	}
	b.WriteString("}\n\n")
	b.WriteString("// nestedRoots are the messages of nestedPackages that can hold a payload,\n")
	b.WriteString("// each walked by visitAdminPayloads as a root.\n")
	b.WriteString("var nestedRoots = map[string]bool{\n")
	for _, r := range roots {
		fmt.Fprintf(&b, "%q: true,\n", r)
	}
	b.WriteString("}")
	return b.String()
}

func newPayloadClassifier(tables payloadTables) (*payloadClassifier, error) {
	seen := map[protoreflect.FullName]bool{}
	var errs []error
	for _, names := range [][]protoreflect.FullName{
		keys(tables.EventBlobs), keys(tables.Opaque), keys(tables.Helpers), keys(tables.Ignored),
	} {
		for _, n := range names {
			if seen[n] {
				errs = append(errs, fmt.Errorf("%s is in more than one table", n))
			}
			seen[n] = true
		}
	}

	for _, n := range keys(tables.RunHistoryBlobs) {
		if !tables.EventBlobs[n] {
			errs = append(errs, fmt.Errorf("%s is in RunHistoryBlobs but not EventBlobs", n))
		}
	}

	for _, n := range keys(tables.HeartbeatDetails) {
		if err := checkPayloadsField(n); err != nil {
			errs = append(errs, fmt.Errorf("heartbeat details: %w", err))
		}
	}

	getters := make(map[protoreflect.FullName]string, len(tables.NamespaceIDs))
	for name, path := range tables.NamespaceIDs {
		g, err := stringGetter("namespace ID", name, path)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		getters[name] = g
	}

	runs := make(map[protoreflect.FullName]runGetters, len(tables.RunIDs))
	for name, paths := range tables.RunIDs {
		var r runGetters
		var err error
		r.workflow, err = stringGetter("workflow ID", name, paths.Workflow)
		errs = append(errs, err)
		r.run, err = stringGetter("run ID", name, paths.Run)
		errs = append(errs, err)
		if paths.TaskQueue != "" {
			r.taskQueue, err = stringGetter("task queue", name, paths.TaskQueue)
			errs = append(errs, err)
		}
		if _, ok := getters[name]; !ok && !hasStringField(name, "namespace_id") {
			errs = append(errs, fmt.Errorf("run of %s: no namespace ID; add it to NamespaceIDs", name))
		}
		runs[name] = r
	}

	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return &payloadClassifier{
		tables:     tables,
		used:       map[protoreflect.FullName]bool{},
		reach:      map[protoreflect.FullName]bool{},
		inertMemo:  map[protoreflect.FullName]bool{},
		nsGetters:  getters,
		runGetters: runs,
	}, nil
}

// checkPayloadsField returns an error unless name is a singular Payloads field.
func checkPayloadsField(name protoreflect.FullName) error {
	d, err := protoregistry.GlobalFiles.FindDescriptorByName(name)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	f, ok := d.(protoreflect.FieldDescriptor)
	if !ok || f.IsList() || f.IsMap() || f.Message() == nil || f.Message().FullName() != payloadsMessage {
		return fmt.Errorf("%s is not a singular Payloads field", name)
	}
	return nil
}

// hasStringField reports whether the message called name has a singular
// string field called field.
func hasStringField(name protoreflect.FullName, field protoreflect.Name) bool {
	d, err := protoregistry.GlobalFiles.FindDescriptorByName(name)
	if err != nil {
		return false
	}
	md, ok := d.(protoreflect.MessageDescriptor)
	return ok && isStringField(md, field)
}

// isStringField reports whether md has a singular string field called field.
func isStringField(md protoreflect.MessageDescriptor, field protoreflect.Name) bool {
	f := md.Fields().ByName(field)
	return f != nil && f.Kind() == protoreflect.StringKind && !f.IsList()
}

// stringGetter returns the getter chain that reads the string field at the
// dotted path from a message of type name. what names the field in errors.
func stringGetter(what string, name protoreflect.FullName, path string) (string, error) {
	d, err := protoregistry.GlobalFiles.FindDescriptorByName(name)
	if err != nil {
		return "", fmt.Errorf("%s of %s: %w", what, name, err)
	}
	md, ok := d.(protoreflect.MessageDescriptor)
	if !ok {
		return "", fmt.Errorf("%s of %s: not a message", what, name)
	}

	var getters []string
	parts := strings.Split(path, ".")
	for i, part := range parts {
		f := md.Fields().ByName(protoreflect.Name(part))
		if f == nil || f.IsList() || f.IsMap() {
			return "", fmt.Errorf("%s of %s: %s is not a singular field of %s", what, name, part, md.FullName())
		}
		getters = append(getters, fmt.Sprintf("Get%s()", camelToPascalCase(f.JSONName())))

		if i == len(parts)-1 {
			if f.Kind() != protoreflect.StringKind {
				return "", fmt.Errorf("%s of %s: %s is not a string", what, name, f.FullName())
			}
			break
		}
		if f.Kind() != protoreflect.MessageKind {
			return "", fmt.Errorf("%s of %s: %s is not a message", what, name, f.FullName())
		}
		md = f.Message()
	}

	return strings.Join(getters, "."), nil
}

// isPublicMessage matches the first public API message on a path that can hold
// a payload. proxy.VisitPayloads covers everything below it. Payload itself is
// left to isServerPayload, because proxy.VisitPayloads does not accept one.
func (c *payloadClassifier) isPublicMessage(vt VisitType, path VisitPath) bool {
	md, ok := vt.AsMessage()
	matched := ok && !vt.Cycle &&
		strings.HasPrefix(string(md.FullName()), publicAPIPrefix) &&
		md.FullName() != payloadMessage &&
		c.canReachPayload(md)
	if matched {
		// Record the use now; the invocation only runs at generation time.
		c.heartbeatField(path)
	}
	return matched
}

// heartbeatField returns the HeartbeatDetails field the message at the end of
// path is held by, marking it used, or "" if there is none. The path ends with
// the message, and the field holding it comes before.
func (c *payloadClassifier) heartbeatField(path VisitPath) protoreflect.FullName {
	if len(path) < 2 {
		return ""
	}
	f, ok := path[len(path)-2].AsField()
	if !ok || !c.tables.HeartbeatDetails[f.FullName()] {
		return ""
	}
	c.used[f.FullName()] = true
	return f.FullName()
}

// isServerPayload matches a Payload held directly by a server-internal message.
// Public parents never get here, isPublicMessage having matched them first.
func (c *payloadClassifier) isServerPayload(vt VisitType, _ VisitPath) bool {
	md, ok := vt.AsMessage()
	return ok && md.FullName() == payloadMessage
}

func (c *payloadClassifier) isEventBlob(vt VisitType, _ VisitPath) bool {
	return c.matchField(vt, c.tables.EventBlobs)
}

func (c *payloadClassifier) isOpaque(vt VisitType, _ VisitPath) bool {
	return c.matchField(vt, c.tables.Opaque)
}

func (c *payloadClassifier) isHelper(vt VisitType, _ VisitPath) bool {
	md, ok := vt.AsMessage()
	if !ok || vt.Cycle {
		return false
	}
	if _, ok := c.tables.Helpers[md.FullName()]; ok {
		c.used[md.FullName()] = true
		return true
	}
	return false
}

// scope returns the code that puts what a message of type md, read from v,
// names on ctx: its namespace ID, and its run when it names one too. It returns
// nothing when the message names no namespace.
func (c *payloadClassifier) scope(v string, md protoreflect.MessageDescriptor) string {
	var lines []string
	if ns := c.namespaceGetter(md); ns != "" {
		lines = append(lines, fmt.Sprintf("ctx = withNamespaceID(ctx, %s.%s)", v, ns))

		if run, ok := c.runGetter(md); ok {
			fields := fmt.Sprintf("NamespaceID: %s.%s, WorkflowID: %s.%s, RunID: %s.%s", v, ns, v, run.workflow, v, run.run)
			if run.taskQueue != "" {
				fields += fmt.Sprintf(", TaskQueue: %s.%s", v, run.taskQueue)
			}
			lines = append(lines, fmt.Sprintf("ctx = withRun(ctx, RunRef{%s})", fields))
		}
	}
	// A memo held as a map of payloads, as in mutable state, has no Memo
	// message to be the payloads' parent, so it goes on the context instead.
	if isMemoMap(md.Fields().ByName("memo")) {
		lines = append(lines, fmt.Sprintf("ctx = withMemo(ctx, %s.GetMemo())", v))
	}
	if len(lines) == 0 {
		return ""
	}

	lines[0] = strings.Replace(lines[0], "ctx =", "ctx :=", 1)
	return strings.Join(lines, "\n")
}

// isMemoMap reports whether f is a memo held as a map of payloads.
func isMemoMap(f protoreflect.FieldDescriptor) bool {
	return f != nil && f.IsMap() && f.MapValue().Message() != nil && f.MapValue().Message().FullName() == payloadMessage
}

// namespaceGetter returns the getter chain reading the namespace ID a message
// of type md names, or nothing when it names none: its own namespace_id field,
// or the one NamespaceIDs points at.
func (c *payloadClassifier) namespaceGetter(md protoreflect.MessageDescriptor) string {
	if getter, ok := c.nsGetters[md.FullName()]; ok {
		return getter
	}
	if isStringField(md, "namespace_id") {
		return "GetNamespaceId()"
	}
	return ""
}

// runGetter returns the getter chains reading the run a message of type md
// names: the fields RunIDs points at, or its own workflow_id and run_id. A
// message with a run_id but no workflow_id, such as NewRunInfo, names no run,
// so a continue-as-new run is visited under its parent's.
func (c *payloadClassifier) runGetter(md protoreflect.MessageDescriptor) (runGetters, bool) {
	if r, ok := c.runGetters[md.FullName()]; ok {
		return r, true
	}
	if isStringField(md, "workflow_id") && isStringField(md, "run_id") {
		return runGetters{workflow: "GetWorkflowId()", run: "GetRunId()"}, true
	}
	return runGetters{}, false
}

func (c *payloadClassifier) matchField(vt VisitType, table map[protoreflect.FullName]bool) bool {
	f, ok := vt.AsField()
	if ok && table[f.FullName()] {
		c.used[f.FullName()] = true
		return true
	}
	return false
}

// check rejects what no handler matched but could still hide a payload:
// recursion the generated code cannot unroll, and bytes, DataBlob, or Any fields
// with no classification. Public messages that cannot hold a payload are pruned,
// since proxy.VisitPayloads owns everything public.
func (c *payloadClassifier) check(vt VisitType, path VisitPath, matched bool) (Action, error) {
	if vt.Cycle {
		// The first occurrence was walked in full, so deeper ones only matter if
		// something below them would generate code.
		if md, ok := vt.AsMessage(); ok && c.isInert(md) {
			return Prune, nil
		}
		return Prune, fmt.Errorf("unhandled recursion: %s at %s; add it to Helpers with a hand-written helper", vt.FullName(), path)
	}
	if md, ok := vt.AsMessage(); ok {
		if _, ok := c.nsGetters[md.FullName()]; ok {
			c.used[md.FullName()] = true
		}
		if _, ok := c.runGetters[md.FullName()]; ok {
			c.used[md.FullName()] = true
		}
	}
	if matched {
		return Descend, nil
	}

	if md, ok := vt.AsMessage(); ok {
		if strings.HasPrefix(string(md.FullName()), publicAPIPrefix) {
			return Prune, nil
		}
		return Descend, nil
	}

	f, ok := vt.AsField()
	if !ok {
		return Descend, nil
	}
	if _, ok := c.tables.Ignored[f.FullName()]; ok {
		c.used[f.FullName()] = true
		return Prune, nil
	}
	if isOpaqueKind(f) {
		return Prune, fmt.Errorf("unclassified field %s at %s; add it to EventBlobs, Opaque, or Ignored", f.FullName(), path)
	}

	return Descend, nil
}

// checkHelpers requires every field a helper does not read to be inert, so that
// a field added to the type later cannot slip past the helper.
// Handled fields that hold messages pull those messages into the check too,
// except bytes, DataBlob, and Any fields, which the helper takes whole.
func (c *payloadClassifier) checkHelpers() error {
	var errs []error
	for name, helper := range c.tables.Helpers {
		handled := map[protoreflect.FullName]bool{}
		for _, f := range helper.Handles {
			handled[f] = false
		}

		d, err := protoregistry.GlobalFiles.FindDescriptorByName(name)
		if err != nil {
			errs = append(errs, fmt.Errorf("helper type %s: %w", name, err))
			continue
		}
		md, ok := d.(protoreflect.MessageDescriptor)
		if !ok {
			errs = append(errs, fmt.Errorf("helper type %s is not a message", name))
			continue
		}

		queue := []protoreflect.MessageDescriptor{md}
		seen := map[protoreflect.FullName]bool{name: true}
		for len(queue) > 0 {
			t := queue[0]
			queue = queue[1:]

			fields := t.Fields()
			for i := range fields.Len() {
				f := fields.Get(i)
				if _, ok := handled[f.FullName()]; ok {
					handled[f.FullName()] = true
					if isOpaqueKind(f) {
						continue
					}
					vf := f
					if f.IsMap() {
						vf = f.MapValue()
					}
					if vf.Kind() == protoreflect.MessageKind && !seen[vf.Message().FullName()] {
						seen[vf.Message().FullName()] = true
						queue = append(queue, vf.Message())
					}
					continue
				}
				if !c.isInertField(f) {
					errs = append(errs, fmt.Errorf("%s is not handled by %s and could hold data; handle it there and list it in Handles", f.FullName(), helper.Name))
				}
			}
		}

		for f, found := range handled {
			if !found {
				errs = append(errs, fmt.Errorf("%s never matched; fix or remove it from the Handles of %s", f, name))
			}
		}
	}

	return errors.Join(errs...)
}

// isInertField reports whether f can hold nothing that would need visiting.
func (c *payloadClassifier) isInertField(f protoreflect.FieldDescriptor) bool {
	if isOpaqueKind(f) {
		_, ignored := c.tables.Ignored[f.FullName()]
		return ignored
	}

	vf := f
	if f.IsMap() {
		vf = f.MapValue()
	}
	if vf.Kind() != protoreflect.MessageKind {
		return true
	}
	return c.isInert(vf.Message())
}

// unused reports table entries that never matched, which are typos or fields
// the server has since removed.
func (c *payloadClassifier) unused() error {
	var names []protoreflect.FullName
	for _, n := range slices.Concat(keys(c.tables.EventBlobs), keys(c.tables.Opaque), keys(c.tables.Helpers), keys(c.tables.Ignored), keys(c.tables.HeartbeatDetails), keys(c.tables.NamespaceIDs), keys(c.tables.RunIDs)) {
		if !c.used[n] {
			names = append(names, n)
		}
	}
	// A message can be in both NamespaceIDs and RunIDs.
	slices.Sort(names)
	names = slices.Compact(names)

	errs := make([]error, 0, len(names))
	for _, n := range names {
		errs = append(errs, fmt.Errorf("%s never matched; fix or remove it", n))
	}
	return errors.Join(errs...)
}

// canReachPayload reports whether a message of type md can hold a payload,
// directly or through any field. An Any counts, since it can hold anything.
// Only answers that did not depend on a message still being worked out are
// memoized, so a cycle cannot leave a wrong "no" behind.
func (c *payloadClassifier) canReachPayload(md protoreflect.MessageDescriptor) bool {
	ok, _ := c.reachable(md, map[protoreflect.FullName]bool{})
	return ok
}

func (c *payloadClassifier) reachable(md protoreflect.MessageDescriptor, inProgress map[protoreflect.FullName]bool) (ok, provisional bool) {
	name := md.FullName()
	if v, ok := c.reach[name]; ok {
		return v, false
	}
	if name == payloadMessage || name == anyMessage {
		c.reach[name] = true
		return true, false
	}
	if inProgress[name] {
		return false, true
	}

	inProgress[name] = true
	defer delete(inProgress, name)

	fields := md.Fields()
	for i := range fields.Len() {
		f := fields.Get(i)
		if f.IsMap() {
			f = f.MapValue()
		}
		if f.Kind() != protoreflect.MessageKind {
			continue
		}
		childOK, childProvisional := c.reachable(f.Message(), inProgress)
		if childOK {
			c.reach[name] = true
			return true, false
		}
		provisional = provisional || childProvisional
	}

	if !provisional {
		c.reach[name] = false
	}
	return false, provisional
}

// isInert reports whether nothing reachable from md would generate code: no
// payload, and no bytes, DataBlob, or Any field that is not on the ignore list.
// Public messages that cannot hold a payload count as inert, matching check,
// which prunes them.
func (c *payloadClassifier) isInert(md protoreflect.MessageDescriptor) bool {
	ok, _ := c.inert(md, map[protoreflect.FullName]bool{})
	return ok
}

func (c *payloadClassifier) inert(md protoreflect.MessageDescriptor, inProgress map[protoreflect.FullName]bool) (ok, provisional bool) {
	name := md.FullName()
	if v, ok := c.inertMemo[name]; ok {
		return v, false
	}
	if c.canReachPayload(md) {
		c.inertMemo[name] = false
		return false, false
	}
	if strings.HasPrefix(string(name), publicAPIPrefix) {
		c.inertMemo[name] = true
		return true, false
	}
	if inProgress[name] {
		return true, true
	}

	inProgress[name] = true
	defer delete(inProgress, name)

	fields := md.Fields()
	for i := range fields.Len() {
		f := fields.Get(i)
		if isOpaqueKind(f) {
			if _, ignored := c.tables.Ignored[f.FullName()]; !ignored {
				c.inertMemo[name] = false
				return false, false
			}
			continue
		}

		vf := f
		if f.IsMap() {
			vf = f.MapValue()
		}
		if vf.Kind() != protoreflect.MessageKind {
			continue
		}
		childOK, childProvisional := c.inert(vf.Message(), inProgress)
		if !childOK {
			c.inertMemo[name] = false
			return false, false
		}
		provisional = provisional || childProvisional
	}

	if !provisional {
		c.inertMemo[name] = true
	}
	return true, provisional
}

// isOpaqueKind reports whether f (or its map value) is a kind of field that can
// carry payloads the walk cannot see: raw bytes, a DataBlob, or an Any.
func isOpaqueKind(f protoreflect.FieldDescriptor) bool {
	if f.IsMap() {
		f = f.MapValue()
	}
	switch f.Kind() {
	case protoreflect.BytesKind:
		return true
	case protoreflect.MessageKind:
		n := f.Message().FullName()
		return n == dataBlobMessage || n == anyMessage
	default:
		return false
	}
}

// isSearchAttributes reports whether the payload at the end of path sits in a
// field named search_attributes, which stays readable so the server can index it.
func isSearchAttributes(path VisitPath) bool {
	if len(path) < 2 {
		return false
	}
	f, ok := path[len(path)-2].AsField()
	return ok && f.Name() == "search_attributes"
}

func returnOnErr(call string) string {
	return fmt.Sprintf("if err := %s; err != nil {\nreturn err\n}", call)
}

func keys[V any](m map[protoreflect.FullName]V) []protoreflect.FullName {
	out := make([]protoreflect.FullName, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
