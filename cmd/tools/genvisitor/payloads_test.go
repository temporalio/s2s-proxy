package main

import (
	"bytes"
	"go/format"
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/server/common/log"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// cloneTables copies t so a test can edit it without touching the real tables.
func cloneTables(t payloadTables) payloadTables {
	return payloadTables{
		EventBlobs: maps.Clone(t.EventBlobs),
		Opaque:     maps.Clone(t.Opaque),
		Helpers:    maps.Clone(t.Helpers),
		Ignored:    maps.Clone(t.Ignored),

		NamespaceIDs: maps.Clone(t.NamespaceIDs),
		WorkflowIDs:  maps.Clone(t.WorkflowIDs),

		DecodeTargets: slices.Clone(t.DecodeTargets),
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

// Messages naming their workflow_id directly are scoped by it, and those in
// WorkflowIDs by the field it points at, beside their namespace ID, so a
// schedule's payloads can be told apart wherever they are visited.
func TestBuildPayloadsScopesByWorkflowID(t *testing.T) {
	out := generatePayloads(t, adminPayloadTables)

	require.Regexp(t, `x\d+ := oneof\.HistoryTaskAttributes\n\t+\{\n\t+ctx := withNamespaceID\(ctx, x\d+\.GetNamespaceId\(\)\)\n\t+ctx = withWorkflowID\(ctx, x\d+\.GetWorkflowId\(\)\)`, out)
	require.Regexp(t, `y\d+ := x\d+\.GetWorkflowState\(\)\n\t+\{\n\t+ctx := withNamespaceID\(ctx, y\d+\.GetExecutionInfo\(\)\.GetNamespaceId\(\)\)\n\t+ctx = withWorkflowID\(ctx, y\d+\.GetExecutionInfo\(\)\.GetWorkflowId\(\)\)`, out)
}

// Memo maps of payloads put each entry's key on the context; other maps of
// payloads, search attributes above all, do not.
func TestBuildPayloadsScopesMemoByKey(t *testing.T) {
	out := generatePayloads(t, adminPayloadTables)

	require.Regexp(t, `for (key\d+), val\d+ := range y\d+\.GetMemo\(\) \{\n\t+ctx := withMemoKey\(ctx, (key\d+)\)`, out)
	require.NotRegexp(t, `for key\d+, val\d+ := range y\d+\.GetSearchAttributes\(\)`, out)
}

func TestBuildPayloadsRejectsBadWorkflowIDPath(t *testing.T) {
	const n protoreflect.FullName = "temporal.server.api.persistence.v1.WorkflowMutableState"
	tables := cloneTables(adminPayloadTables)
	tables.WorkflowIDs[n] = "execution_info.nope"

	_, err := buildPayloads(log.NewNoopLogger(), tables)
	require.ErrorContains(t, err, "workflow ID of "+string(n)+": nope is not a singular field")
}
