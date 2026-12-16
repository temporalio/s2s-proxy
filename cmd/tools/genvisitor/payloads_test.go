package main

import (
	"bytes"
	"go/format"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/server/common/log"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// cloneTables copies t so a test can edit it without touching the real tables.
func cloneTables(t payloadTables) payloadTables {
	return payloadTables{
		EventBlobs:       maps.Clone(t.EventBlobs),
		RunHistoryBlobs:  maps.Clone(t.RunHistoryBlobs),
		HeartbeatDetails: maps.Clone(t.HeartbeatDetails),
		Opaque:           maps.Clone(t.Opaque),
		Helpers:          maps.Clone(t.Helpers),
		Ignored:          maps.Clone(t.Ignored),

		NamespaceIDs: maps.Clone(t.NamespaceIDs),
		RunIDs:       maps.Clone(t.RunIDs),

		DecodeTargets:  slices.Clone(t.DecodeTargets),
		NestedPackages: slices.Clone(t.NestedPackages),
	}
}

func TestBuildPayloadsSucceedsWithRealTables(t *testing.T) {
	_, err := buildPayloads(log.NewNoopLogger(), adminPayloadTables)
	require.NoError(t, err)
}

// Decode targets are walked as roots of their own, so the helper that decodes a
// blob into one can hand it back to visitAdminPayloads.
func TestBuildPayloadsWalksDecodeTargets(t *testing.T) {
	e, err := buildPayloads(log.NewNoopLogger(), adminPayloadTables)
	require.NoError(t, err)

	var roots []protoreflect.FullName
	for _, vt := range e.root.SortedTypes() {
		roots = append(roots, vt.FullName())
	}
	require.Contains(t, roots, protoreflect.FullName("temporal.server.api.persistence.v1.TransferTaskInfo"))
}

func TestBuildPayloadsRejectsUnknownDecodeTarget(t *testing.T) {
	tables := cloneTables(adminPayloadTables)
	tables.DecodeTargets = append(tables.DecodeTargets, "temporal.server.api.persistence.v1.NopeTaskInfo")

	_, err := buildPayloads(log.NewNoopLogger(), tables)
	require.ErrorContains(t, err, "decode target temporal.server.api.persistence.v1.NopeTaskInfo")
}

func TestBuildPayloadsRejectsUnknownNestedPackage(t *testing.T) {
	tables := cloneTables(adminPayloadTables)
	tables.NestedPackages = append(tables.NestedPackages, "temporal.server.api.nope.v1")

	_, err := buildPayloads(log.NewNoopLogger(), tables)
	require.ErrorContains(t, err, "nested package temporal.server.api.nope.v1: no registered messages")
}

func TestBuildPayloadsRejectsUnclassifiedField(t *testing.T) {
	tables := cloneTables(adminPayloadTables)
	delete(tables.Opaque, "temporal.server.api.replication.v1.ReplicationTask.data")

	_, err := buildPayloads(log.NewNoopLogger(), tables)
	require.ErrorContains(t, err, "unclassified field temporal.server.api.replication.v1.ReplicationTask.data")
}

func TestBuildPayloadsRejectsStaleEntry(t *testing.T) {
	tables := cloneTables(adminPayloadTables)
	tables.Ignored["temporal.server.api.replication.v1.ReplicationTask.nope"] = "typo"

	_, err := buildPayloads(log.NewNoopLogger(), tables)
	require.ErrorContains(t, err, "temporal.server.api.replication.v1.ReplicationTask.nope never matched")
}

func TestBuildPayloadsRejectsUnhandledRecursion(t *testing.T) {
	tables := cloneTables(adminPayloadTables)
	delete(tables.Helpers, "temporal.server.api.persistence.v1.StateMachineNode")

	_, err := buildPayloads(log.NewNoopLogger(), tables)
	require.ErrorContains(t, err, "unhandled recursion: temporal.server.api.persistence.v1.StateMachineNode")
}

func TestBuildPayloadsRejectsOverlappingTables(t *testing.T) {
	tables := cloneTables(adminPayloadTables)
	const f protoreflect.FullName = "temporal.server.api.replication.v1.ReplicationTask.data"
	tables.EventBlobs[f] = true

	_, err := buildPayloads(log.NewNoopLogger(), tables)
	require.ErrorContains(t, err, string(f)+" is in more than one table")
}

// A recursive type is only safe to cut short when nothing below it would
// generate code. Making one of ReplicationTaskInfo's bytes fields opaque means
// deeper task_equivalents would need visiting too, so the recursion is refused.
func TestBuildPayloadsRejectsRecursionAboveOpaqueData(t *testing.T) {
	tables := cloneTables(adminPayloadTables)
	const f protoreflect.FullName = "temporal.server.api.persistence.v1.ReplicationTaskInfo.branch_token"
	delete(tables.Ignored, f)
	tables.Opaque[f] = true

	_, err := buildPayloads(log.NewNoopLogger(), tables)
	require.ErrorContains(t, err, "unhandled recursion: temporal.server.api.persistence.v1.ReplicationTaskInfo")
}

func TestGeneratePayloadsMatchesCheckedIn(t *testing.T) {
	got, err := generate(log.NewNoopLogger(), "admin-payloads", nil)
	require.NoError(t, err)

	want, err := os.ReadFile("../../../interceptor/admin_payloads_gen.go")
	require.NoError(t, err)
	require.Equal(t, string(want), string(got), "run make genvisitor-admin-payloads")
}

// A helper only reads the fields it declares. Any other field that could hold
// data would be skipped, so generation must refuse.
func TestBuildPayloadsRejectsUnhandledFieldOfHelperType(t *testing.T) {
	tables := cloneTables(adminPayloadTables)
	const n protoreflect.FullName = "temporal.server.api.persistence.v1.StateMachineNode"
	h := tables.Helpers[n]
	h.Handles = slices.DeleteFunc(slices.Clone(h.Handles), func(f protoreflect.FullName) bool { return f == n+".data" })
	tables.Helpers[n] = h

	_, err := buildPayloads(log.NewNoopLogger(), tables)
	require.ErrorContains(t, err, "temporal.server.api.persistence.v1.StateMachineNode.data is not handled by visitStateMachineNode")
}

// A task blob only decodes alongside its category, so the whole task goes to a
// helper, which has to keep reading the blob.
func TestBuildPayloadsRejectsAddTasksHelperSkippingBlob(t *testing.T) {
	tables := cloneTables(adminPayloadTables)
	const n protoreflect.FullName = "temporal.server.api.adminservice.v1.AddTasksRequest.Task"
	h := tables.Helpers[n]
	h.Handles = slices.DeleteFunc(slices.Clone(h.Handles), func(f protoreflect.FullName) bool { return f == n+".blob" })
	tables.Helpers[n] = h

	_, err := buildPayloads(log.NewNoopLogger(), tables)
	require.ErrorContains(t, err, "temporal.server.api.adminservice.v1.AddTasksRequest.Task.blob is not handled by visitAddTasksRequestTask")
}

func TestBuildPayloadsRejectsStaleHelperHandles(t *testing.T) {
	tables := cloneTables(adminPayloadTables)
	const n protoreflect.FullName = "temporal.server.api.persistence.v1.StateMachineNode"
	h := tables.Helpers[n]
	h.Handles = append(slices.Clone(h.Handles), n+".nope")
	tables.Helpers[n] = h

	_, err := buildPayloads(log.NewNoopLogger(), tables)
	require.ErrorContains(t, err, "temporal.server.api.persistence.v1.StateMachineNode.nope never matched")
}

// generatePayloads returns the formatted source for tables.
func generatePayloads(t *testing.T, tables payloadTables) string {
	t.Helper()
	e, err := buildPayloads(log.NewNoopLogger(), tables)
	require.NoError(t, err)

	var buf bytes.Buffer
	require.NoError(t, e.Generate(&buf))
	src, err := format.Source(buf.Bytes())
	require.NoError(t, err)
	return string(src)
}

// Messages naming their namespace_id directly are scoped by it, and those in
// NamespaceIDs by the field it points at, so mutable state's activities and
// buffered events are covered, not just its execution info.
func TestBuildPayloadsScopesByNamespaceID(t *testing.T) {
	out := generatePayloads(t, adminPayloadTables)

	require.Regexp(t, `x\d+ := oneof\.SyncActivityTaskAttributes\n\t+\{\n\t+ctx := withNamespaceID\(ctx, x\d+\.GetNamespaceId\(\)\)`, out)
	require.Regexp(t, `y\d+ := x\d+\.GetWorkflowState\(\)\n\t+\{\n\t+ctx := withNamespaceID\(ctx, y\d+\.GetExecutionInfo\(\)\.GetNamespaceId\(\)\)`, out)
}

// scopeBlocks returns every block opened right after a match of re, from its
// opening brace to the matching closing one.
func scopeBlocks(t *testing.T, out, re string) []string {
	t.Helper()
	var blocks []string
	for _, m := range regexp.MustCompile(re).FindAllStringIndex(out, -1) {
		start := m[1] + strings.Index(out[m[1]:], "{")
		depth := 0
		for i := start; i < len(out); i++ {
			switch out[i] {
			case '{':
				depth++
			case '}':
				depth--
			}
			if depth == 0 {
				blocks = append(blocks, out[start:i+1])
				break
			}
		}
	}
	require.NotEmpty(t, blocks, "no scope block after %s", re)
	return blocks
}

// Every run-bearing part of a message is scoped by its run, alongside its
// namespace, so payloads below it know which run they belong to. A new run
// from continue-as-new is visited under its parent's run and opens no scope of
// its own.
func TestPayloadsScopesRun(t *testing.T) {
	out := generatePayloads(t, adminPayloadTables)

	const attrRun = `ctx = withRun\(ctx, RunRef\{NamespaceID: x\d+\.GetNamespaceId\(\), WorkflowID: x\d+\.GetWorkflowId\(\), RunID: x\d+\.GetRunId\(\)\}\)`
	for _, attrs := range []string{
		"HistoryTaskAttributes",
		"SyncActivityTaskAttributes",
		"BackfillHistoryTaskAttributes",
		"SyncVersionedTransitionTaskAttributes",
	} {
		t.Run(attrs, func(t *testing.T) {
			require.Regexp(t, `x\d+ := oneof\.`+attrs+`\n\t+\{\n\t+ctx := withNamespaceID\(ctx, x\d+\.GetNamespaceId\(\)\)\n\t+`+attrRun, out)
		})
	}

	require.Regexp(t, `y\d+ := x\d+\.GetWorkflowState\(\)\n\t+\{\n\t+ctx := withNamespaceID\(ctx, y\d+\.GetExecutionInfo\(\)\.GetNamespaceId\(\)\)\n\t+`+
		`ctx = withRun\(ctx, RunRef\{NamespaceID: y\d+\.GetExecutionInfo\(\)\.GetNamespaceId\(\), WorkflowID: y\d+\.GetExecutionInfo\(\)\.GetWorkflowId\(\), RunID: y\d+\.GetExecutionState\(\)\.GetRunId\(\), TaskQueue: y\d+\.GetExecutionInfo\(\)\.GetTaskQueue\(\)\}\)`, out)

	// The new run's events are visited right where they are read, directly in
	// the parent's block: no block opens between the getter and the visit.
	const newRunInfo = `GetNewRunInfo\(\)\n\t+y\d+ := y\d+\.GetEventBatch\(\)\n\t+if err := visitEventBlob\(ctx, opts, y\d+\)`
	const newRunEvents = `GetNewRunEvents\(\)\n\t+if err := visitEventBlob\(ctx, opts, y\d+\)`
	for parent, newRun := range map[string]string{
		"HistoryTaskAttributes":                 newRunEvents,
		"BackfillHistoryTaskAttributes":         newRunInfo,
		"SyncVersionedTransitionTaskAttributes": newRunInfo,
	} {
		t.Run("new run in "+parent, func(t *testing.T) {
			for _, block := range scopeBlocks(t, out, `x\d+ := oneof\.`+parent+`\n`) {
				loc := regexp.MustCompile(newRun).FindStringIndex(block)
				require.NotNil(t, loc, "new run not visited in:\n%s", block)
				before := block[:loc[0]]
				require.Equal(t, 1, strings.Count(before, "{")-strings.Count(before, "}"), "new run not directly in its parent's scope:\n%s", block)
			}
		})
	}
}

func TestBuildPayloadsRejectsBadRunIDs(t *testing.T) {
	const n protoreflect.FullName = "temporal.server.api.persistence.v1.WorkflowMutableState"
	t.Run("bad path", func(t *testing.T) {
		tables := cloneTables(adminPayloadTables)
		r := tables.RunIDs[n]
		r.Run = "execution_state.nope"
		tables.RunIDs[n] = r

		_, err := buildPayloads(log.NewNoopLogger(), tables)
		require.ErrorContains(t, err, "run ID of "+string(n)+": nope is not a singular field of temporal.server.api.persistence.v1.WorkflowExecutionState")
	})
	t.Run("no namespace ID", func(t *testing.T) {
		tables := cloneTables(adminPayloadTables)
		delete(tables.NamespaceIDs, n)

		_, err := buildPayloads(log.NewNoopLogger(), tables)
		require.ErrorContains(t, err, "run of "+string(n)+": no namespace ID")
	})
}

func TestBuildPayloadsRejectsBadNamespaceIDPath(t *testing.T) {
	const n protoreflect.FullName = "temporal.server.api.persistence.v1.WorkflowMutableState"
	for path, want := range map[string]string{
		"execution_info.nope":         "nope is not a singular field of temporal.server.api.persistence.v1.WorkflowExecutionInfo",
		"execution_info":              "temporal.server.api.persistence.v1.WorkflowMutableState.execution_info is not a string",
		"activity_infos.namespace_id": "activity_infos is not a singular field",
	} {
		t.Run(path, func(t *testing.T) {
			tables := cloneTables(adminPayloadTables)
			tables.NamespaceIDs[n] = path

			_, err := buildPayloads(log.NewNoopLogger(), tables)
			require.ErrorContains(t, err, "namespace ID of "+string(n)+": "+want)
		})
	}
}

func TestBuildPayloadsRejectsStaleNamespaceID(t *testing.T) {
	tables := cloneTables(adminPayloadTables)
	// A real message with a real path, but nothing the walk reaches.
	tables.NamespaceIDs["temporal.server.api.persistence.v1.NamespaceDetail"] = "info.id"

	_, err := buildPayloads(log.NewNoopLogger(), tables)
	require.ErrorContains(t, err, "temporal.server.api.persistence.v1.NamespaceDetail never matched")
}

// Blobs holding the scoped run's own history go through visitRunHistoryBlob,
// which reads the run's task queue from its started event. Every other event
// blob, a continue-as-new run's events and reapplied events included, goes
// through visitEventBlob.
func TestPayloadsReadsTaskQueueFromOwnRunHistory(t *testing.T) {
	out := generatePayloads(t, adminPayloadTables)

	for _, own := range []string{
		`GetEvents\(\)\n\t+if err := visitRunHistoryBlob\(ctx, opts, y\d+\)`,
		`range x\d+\.GetEventsBatches\(\) \{\n\t+if err := visitRunHistoryBlob\(ctx, opts, item\d+\)`,
		`range root\.GetHistoryBatches\(\) \{\n\t+if err := visitRunHistoryBlob\(ctx, opts, item\d+\)`,
	} {
		require.Regexp(t, own, out)
	}
	require.Regexp(t, `y\d+ := root\.GetEvents\(\)\n\t+if err := visitEventBlob\(ctx, opts, y\d+\)`, out, "reapplied events")
	require.NotRegexp(t, `GetNewRunEvents\(\)\n\t+if err := visitRunHistoryBlob`, out)
	require.NotRegexp(t, `GetEventBatch\(\)\n\t+if err := visitRunHistoryBlob`, out)
}

func TestBuildPayloadsRejectsRunHistoryBlobOutsideEventBlobs(t *testing.T) {
	tables := cloneTables(adminPayloadTables)
	const f protoreflect.FullName = "temporal.server.api.replication.v1.ReplicationTask.data"
	tables.RunHistoryBlobs[f] = true

	_, err := buildPayloads(log.NewNoopLogger(), tables)
	require.ErrorContains(t, err, string(f)+" is in RunHistoryBlobs but not EventBlobs")
}

// Mutable state holds its memo as a map of payloads, with no Memo message to
// be their parent, so its scope puts the memo on the context.
func TestPayloadsScopesMemo(t *testing.T) {
	out := generatePayloads(t, adminPayloadTables)

	require.Regexp(t, `y(\d+) := y\d+\.GetExecutionInfo\(\)\n\t+\{\n\t+ctx := withNamespaceID\(ctx, y\d+\.GetNamespaceId\(\)\)\n\t+ctx = withMemo\(ctx, y\d+\.GetMemo\(\)\)\n\t+for _, val\d+ := range y\d+\.GetMemo\(\)`, out)
}
