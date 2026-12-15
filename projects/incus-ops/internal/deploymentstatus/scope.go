package deploymentstatus

import "strings"

// Scope selects which resources belong to the current status quo. By
// default it keeps resources in the accepted Git snapshot and every resource
// that still needs attention, and leaves out settled records: out-of-Git
// resources the reconciler retains, and proven-absent orphans.
type Scope struct {
	IncludeRetained bool
	IncludeHistory  bool
}

// Settled reports a resource outside the accepted snapshot that needs no
// further action. Evaluate skips exactly these resources.
func Settled(resource Resource) bool {
	return !resource.Accepted && resource.Reconciliation.State == Verified &&
		(resource.Retained || provenAbsent(resource))
}

// Includes reports whether the scope shows the resource.
func (s Scope) Includes(resource Resource) bool {
	if !Settled(resource) {
		return true
	}
	if provenAbsent(resource) {
		return s.IncludeHistory
	}
	return s.IncludeRetained
}

// Filter returns the resources in scope, in their original order.
func (s Scope) Filter(resources []Resource) []Resource {
	result := make([]Resource, 0, len(resources))
	for _, resource := range resources {
		if s.Includes(resource) {
			result = append(result, resource)
		}
	}
	return result
}

// Select returns the resources matching kind, name and pool. Empty selectors
// match everything.
func Select(resources []Resource, kind, name, pool string) []Resource {
	result := make([]Resource, 0, len(resources))
	for _, resource := range resources {
		if (kind == "" || strings.EqualFold(resource.Kind, kind)) && (name == "" || resource.Name == name) &&
			(pool == "" || resource.Pool == pool) {
			result = append(result, resource)
		}
	}
	return result
}
