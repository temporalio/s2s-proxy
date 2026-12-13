package main

import (
	"bytes"
	"go/format"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/server/common/log"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

func newTestEmitter(t *testing.T) *Emitter {
	t.Helper()
	e := NewEmitter(log.NewNoopLogger(), CurrentVersion)
	e.SetPackageName("test")
	e.SetFunctionSignature("func visit(vAny any) error")
	e.SetFunctionTrailer("return nil")
	return e
}

func visitByName(t *testing.T, e *Emitter, name protoreflect.FullName) {
	t.Helper()
	mt, err := protoregistry.GlobalTypes.FindMessageByName(name)
	require.NoError(t, err)
	e.Visit(mt)
}

func TestEmitterImportsOnlyNamedPackages(t *testing.T) {
	e := newTestEmitter(t)
	e.AddHandler(
		func(vt VisitType, _ VisitPath) bool { return vt.GoTypeName() == "Failure" },
		func(v string) string { return "_ = " + v },
	)
	visitByName(t, e, "temporal.server.api.adminservice.v1.StreamWorkflowReplicationMessagesResponse")

	var buf bytes.Buffer
	require.NoError(t, e.Generate(&buf))
	out := buf.String()
	require.Contains(t, out, `"go.temporal.io/server/api/adminservice/v1"`, "root case type")
	require.NotContains(t, out, `"go.temporal.io/api/failure/v1"`, "only reached through getters, never named")
}

// payloadHandlerOutput generates with a handler on every Payload for the given
// roots and returns the output.
func payloadHandlerOutput(t *testing.T, roots ...protoreflect.FullName) string {
	t.Helper()
	e := newTestEmitter(t)
	e.AddHandler(
		func(vt VisitType, _ VisitPath) bool {
			return vt.GoTypeName() == "Payload" || vt.GoTypeName() == "DataBlob"
		},
		func(v string) string { return "_ = " + v },
	)
	for _, r := range roots {
		visitByName(t, e, r)
	}

	var buf bytes.Buffer
	require.NoError(t, e.Generate(&buf))
	src, err := format.Source(buf.Bytes())
	require.NoError(t, err)
	return string(src)
}

func TestEmitterNamesNestedRootTypes(t *testing.T) {
	out := payloadHandlerOutput(t,
		"temporal.server.api.adminservice.v1.AddTasksRequest.Task",
		"temporal.server.api.adminservice.v1.Task",
	)
	require.Contains(t, out, "case *serverapiadminservice.AddTasksRequest_Task:")
}

// Sibling chains of singular fields share one Go scope, so a variable from the
// first chain must not be handed out again to the second.
func TestEmitterDoesNotRedeclareVariablesInScope(t *testing.T) {
	out := payloadHandlerOutput(t, "temporal.server.api.adminservice.v1.DescribeMutableStateResponse")

	m := regexp.MustCompile(`\n(\t+)(\w+) := root\.GetDatabaseMutableState\(\)`).FindStringSubmatch(out)
	require.NotNil(t, m)
	decl := "\n" + m[1] + m[2] + " := "
	require.Equal(t, 1, strings.Count(out, decl), "%s is declared more than once at the same depth:\n%s", m[2], out)
}
