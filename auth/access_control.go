package auth

type (
	AccessControl struct {
		allowedMap map[string]bool
	}
)

func NewAccesControl(allowedList []string) *AccessControl {
	allowedMap := make(map[string]bool)
	for _, allowed := range allowedList {
		allowedMap[allowed] = true
	}
	return &AccessControl{
		allowedMap: allowedMap,
	}
}

// NewNamespaceAccessControl builds the namespace ACL from allowedNamespaces. A non-empty list also allows the empty
// name. Workflow commands such as StartChildWorkflowExecution, SignalExternalWorkflowExecution and
// RequestCancelExternalWorkflowExecution may leave their namespace empty, and the server reads that as the namespace
// of the request, which the ACL already checks. An empty list allows every namespace, as before.
func NewNamespaceAccessControl(allowedNamespaces []string) *AccessControl {
	if len(allowedNamespaces) == 0 {
		return NewAccesControl(nil)
	}
	return NewAccesControl(append(allowedNamespaces[:len(allowedNamespaces):len(allowedNamespaces)], ""))
}

func (a *AccessControl) IsAllowed(name string) bool {
	if len(a.allowedMap) == 0 {
		return true
	}

	return a.allowedMap[name]
}
