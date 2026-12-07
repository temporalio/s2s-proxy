package interceptor

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/api/command/v1"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/server/common/api"
	"go.temporal.io/server/common/log"
	"google.golang.org/grpc"

	"github.com/temporalio/s2s-proxy/auth"
)

func TestMethodAccessControlInterceptor(t *testing.T) {
	cases := []struct {
		name                       string
		adminServiceAllowedMethods []string
		allowedNamespaces          []string
		notAllowed                 bool
	}{
		{
			name: "no AccessControl",
		},
		{
			name:                       "With AccessControl Allowed",
			adminServiceAllowedMethods: []string{"UnaryAllowedMethod", "StreamAllowedMethod"},
		},
		{
			name:                       "With AccessControl Not Allowed",
			adminServiceAllowedMethods: []string{"NotAllowedMethod"},
			notAllowed:                 true,
		},
	}

	logger := log.NewTestLogger()
	unaryHandler := func(ctx context.Context, req any) (any, error) {
		return nil, nil
	}

	unaryInfo := &grpc.UnaryServerInfo{
		FullMethod: api.AdminServicePrefix + "/" + "UnaryAllowedMethod",
	}

	streamHandler := func(srv any, stream grpc.ServerStream) error {
		return nil
	}

	streamInfo := &grpc.StreamServerInfo{
		FullMethod: api.AdminServicePrefix + "/" + "StreamAllowedMethod",
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			i := NewAccessControlInterceptor(logger, c.adminServiceAllowedMethods, nil, c.allowedNamespaces)
			_, err := i.Intercept(context.Background(), nil, unaryInfo, unaryHandler)
			if c.notAllowed {
				require.ErrorContains(t, err, "PermissionDenied")
			} else {
				require.NoError(t, err)
			}

			err = i.StreamIntercept(nil, nil, streamInfo, streamHandler)
			if c.notAllowed {
				require.ErrorContains(t, err, "PermissionDenied")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestOperatorServiceAccessControl(t *testing.T) {
	cases := []struct {
		name                          string
		operatorServiceAllowedMethods []string
		calledMethod                  string
		notAllowed                    bool
	}{
		{
			name:         "no AccessControl allows all",
			calledMethod: "ListSearchAttributes",
		},
		{
			name:                          "allowed method",
			operatorServiceAllowedMethods: []string{"ListSearchAttributes"},
			calledMethod:                  "ListSearchAttributes",
		},
		{
			name:                          "method not in allowlist",
			operatorServiceAllowedMethods: []string{"ListSearchAttributes"},
			calledMethod:                  "AddSearchAttributes",
			notAllowed:                    true,
		},
	}

	logger := log.NewTestLogger()
	unaryHandler := func(ctx context.Context, req any) (any, error) {
		return nil, nil
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			i := NewAccessControlInterceptor(logger, nil, c.operatorServiceAllowedMethods, nil)
			unaryInfo := &grpc.UnaryServerInfo{
				FullMethod: api.OperatorServicePrefix + c.calledMethod,
			}
			_, err := i.Intercept(context.Background(), nil, unaryInfo, unaryHandler)
			if c.notAllowed {
				require.ErrorContains(t, err, "PermissionDenied")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestAllowedWorkflowMigrationAPIs(t *testing.T) {
	cases := []struct {
		methodName string
		expAllowed bool
	}{
		{
			methodName: "StartWorkflowExecution",
			expAllowed: true,
		},
		{
			methodName: "DeprecateNamespace",
			expAllowed: false,
		},
		{
			methodName: "RegisterNamespace",
			expAllowed: false,
		},
	}

	logger := log.NewTestLogger()
	i := NewAccessControlInterceptor(logger, nil, nil, nil)

	unaryHandler := func(ctx context.Context, req any) (any, error) {
		return nil, nil
	}

	for _, c := range cases {
		t.Run(c.methodName, func(t *testing.T) {
			unaryInfo := &grpc.UnaryServerInfo{
				FullMethod: api.WorkflowServicePrefix + "/" + c.methodName,
			}

			_, err := i.Intercept(context.Background(), nil, unaryInfo, unaryHandler)
			if !c.expAllowed {
				require.ErrorContains(t, err, "PermissionDenied")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func testNamespaceAccessControl(t *testing.T, objCases []objCase) {
	testcases := []struct {
		testName    string
		inputNSName string
		access      *auth.AccessControl
		expAllowed  bool
	}{
		{
			testName:    "nil AccessControl",
			inputNSName: "AllowedNamespace",
			expAllowed:  true,
		},
		{
			testName:    "allowed namespace",
			inputNSName: "AllowedNamespace",
			access:      auth.NewAccesControl([]string{"AllowedNamespace"}),
			expAllowed:  true,
		},
		{
			testName:    "not allowed Namespace",
			inputNSName: "NotAllowedNamespace",
			access:      auth.NewAccesControl([]string{"AllowedNamespace"}),
			expAllowed:  false,
		},
	}

	logger := log.NewTestLogger()
	for _, c := range objCases {
		t.Run(c.objName, func(t *testing.T) {
			for _, ts := range testcases {
				t.Run(ts.testName, func(t *testing.T) {
					input := c.makeType(ts.inputNSName)
					allowed, err := isNamespaceAccessAllowed(logger, input, ts.access)
					if len(c.expError) != 0 {
						require.ErrorContains(t, err, c.expError)
					} else {
						require.NoError(t, err)
						if c.containsObj {
							require.Equal(t, ts.expAllowed, allowed)
						} else {
							require.True(t, allowed)
						}

						var expOutput any
						if c.makeExpected != nil {
							expOutput = c.makeExpected(ts.inputNSName)
						} else {
							expOutput = c.makeType(ts.inputNSName)
						}

						require.Equal(t, expOutput, input)
					}
				})
			}
		})
	}
}

func TestNamespaceAccessControl(t *testing.T) {
	testNamespaceAccessControl(t, generateNamespaceObjCases())
	testNamespaceAccessControl(t, generateNamespaceReplicationMessages())
}

// Commands that leave their namespace empty target the namespace of the request. The ACL must allow them when the
// request namespace is allowed, and still deny a request whose own namespace is not allowed.
func TestNamespaceAccessControlEmptyCommandNamespace(t *testing.T) {
	respond := func(requestNS, commandNS string) *workflowservice.RespondWorkflowTaskCompletedRequest {
		return &workflowservice.RespondWorkflowTaskCompletedRequest{
			Namespace: requestNS,
			Commands: []*command.Command{
				{
					CommandType: enums.COMMAND_TYPE_START_CHILD_WORKFLOW_EXECUTION,
					Attributes: &command.Command_StartChildWorkflowExecutionCommandAttributes{
						StartChildWorkflowExecutionCommandAttributes: &command.StartChildWorkflowExecutionCommandAttributes{
							Namespace:  commandNS, //nolint:staticcheck // deprecated upstream but still sent by the Java SDK
							WorkflowId: "child",
						},
					},
				},
				{
					CommandType: enums.COMMAND_TYPE_SIGNAL_EXTERNAL_WORKFLOW_EXECUTION,
					Attributes: &command.Command_SignalExternalWorkflowExecutionCommandAttributes{
						SignalExternalWorkflowExecutionCommandAttributes: &command.SignalExternalWorkflowExecutionCommandAttributes{
							Namespace:  commandNS, //nolint:staticcheck // deprecated upstream but still sent by the Java SDK
							SignalName: "sig",
						},
					},
				},
				{
					CommandType: enums.COMMAND_TYPE_REQUEST_CANCEL_EXTERNAL_WORKFLOW_EXECUTION,
					Attributes: &command.Command_RequestCancelExternalWorkflowExecutionCommandAttributes{
						RequestCancelExternalWorkflowExecutionCommandAttributes: &command.RequestCancelExternalWorkflowExecutionCommandAttributes{
							Namespace: commandNS, //nolint:staticcheck // deprecated upstream but still sent by the Java SDK
						},
					},
				},
			},
		}
	}
	cases := []struct {
		name       string
		allowed    []string
		requestNS  string
		commandNS  string
		expAllowed bool
	}{
		{name: "empty command namespace", allowed: []string{"ns1"}, requestNS: "ns1", commandNS: "", expAllowed: true},
		{name: "same command namespace", allowed: []string{"ns1"}, requestNS: "ns1", commandNS: "ns1", expAllowed: true},
		{name: "other command namespace", allowed: []string{"ns1"}, requestNS: "ns1", commandNS: "ns2", expAllowed: false},
		{name: "request namespace not allowed", allowed: []string{"ns1"}, requestNS: "ns2", commandNS: "", expAllowed: false},
		{name: "no ACL", allowed: nil, requestNS: "ns2", commandNS: "", expAllowed: true},
	}

	info := &grpc.UnaryServerInfo{FullMethod: api.WorkflowServicePrefix + "RespondWorkflowTaskCompleted"}
	handler := func(context.Context, any) (any, error) { return nil, nil }
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			i := NewAccessControlInterceptor(log.NewTestLogger(), nil, nil, c.allowed)
			_, err := i.Intercept(context.Background(), respond(c.requestNS, c.commandNS), info, handler)
			if c.expAllowed {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "PermissionDenied")
			}
		})
	}
}
