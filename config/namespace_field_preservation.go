package config

import (
	"fmt"
	"strings"

	"go.temporal.io/proxy/pkg/validation"
)

// NamespaceFieldPreservation lists the fields owned by each receiving cluster.
type NamespaceFieldPreservation struct {
	// Pointers retain null entries so validation can report their indexes.
	Local  []*string `yaml:"local"`
	Remote []*string `yaml:"remote"`
}

// NamespaceFields holds the validated selectors for a single receiver.
type NamespaceFields struct {
	DataKeys    []string
	Description bool
}

// NamespaceFieldsToPreserve validates and parses the receiver lists.
func (c *ClusterConnConfig) NamespaceFieldsToPreserve() (local, remote NamespaceFields, err error) {
	policy := c.PreserveNamespaceFields
	if len(policy.Remote) != 0 && c.ACLPolicy != nil && len(c.ACLPolicy.AllowedNamespaces) != 0 {
		return NamespaceFields{}, NamespaceFields{}, validation.Error{
			Field:   "preserveNamespaceFields.remote",
			Message: "requires a trusted UUID-based read route and cannot be used with aclPolicy.allowedNamespaces",
		}
	}
	local, err = parseNamespaceFields("preserveNamespaceFields.local", policy.Local)
	if err != nil {
		return NamespaceFields{}, NamespaceFields{}, err
	}
	remote, err = parseNamespaceFields("preserveNamespaceFields.remote", policy.Remote)
	return local, remote, err
}

func parseNamespaceFields(path string, selectors []*string) (NamespaceFields, error) {
	var fields NamespaceFields
	seen := make(map[string]bool, len(selectors))
	for i, entry := range selectors {
		if entry == nil {
			return NamespaceFields{}, validation.Error{
				Field: fmt.Sprintf("%s[%d]", path, i), Message: "selector must be a string, got null",
			}
		}
		selector := *entry
		key, isDataKey := strings.CutPrefix(selector, "info.data.")
		var problem string
		switch {
		case seen[selector]:
			problem = "duplicate selector"
		case selector == "info.description":
			fields.Description = true
		case !isDataKey || strings.TrimSpace(key) == "" || strings.ContainsAny(key, "*?[]"):
			problem = "expected info.description or info.data.<literal key>"
		default:
			fields.DataKeys = append(fields.DataKeys, key)
		}
		if problem != "" {
			return NamespaceFields{}, validation.Error{
				Field: fmt.Sprintf("%s[%d]", path, i), Message: fmt.Sprintf("%q: %s", selector, problem),
			}
		}
		seen[selector] = true
	}
	return fields, nil
}
