// Package admin is the one implementation of the administrators' actions:
// the service mode, incidents, events and resource status overrides. The
// REST API (Extensions), the CLI (cmd/htcondor-iri) and the web interface
// (through the REST API) all call it, so each action is validated, stored
// and audited the same way whichever surface asked for it.
package admin

import (
	"github.com/bbockelm/htcondor-iri/identity"
	"github.com/bbockelm/htcondor-iri/internal/iriaudit"
	"github.com/bbockelm/htcondor-iri/iri"
)

// Operation is one state-changing admin operation and where each surface
// offers it.
type Operation struct {
	// Name identifies the operation, e.g. "incident.open". The web
	// interface marks the control for it with data-admin-op="<Name>".
	Name string
	// Summary describes it.
	Summary string
	// Method and Path are its REST endpoint.
	Method, Path string
	// ID is the REST operationId.
	ID string
	// CLI is its command line, without the program name; a word with
	// alternatives lists them separated by "|".
	CLI []string
	// AuditType is the type of its audit event.
	AuditType string
}

// Audit event types.
const (
	AuditMode           = iriaudit.Mode
	AuditIncident       = iriaudit.Incident
	AuditEvent          = iriaudit.StatusEvent
	AuditResourceStatus = iriaudit.ResourceStatus
	AuditLinked         = identity.AuditLinked
	AuditUnlinked       = identity.AuditUnlinked
)

// Operation names.
const (
	OpSetMode             = "mode.set"
	OpOpenIncident        = "incident.open"
	OpUpdateIncident      = "incident.update"
	OpResolveIncident     = "incident.resolve"
	OpAddEvent            = "event.add"
	OpSetResourceStatus   = "resource-status.set"
	OpClearResourceStatus = "resource-status.clear"
	OpLinkIdentity        = "identity.link"
	OpUnlinkIdentity      = "identity.unlink"
)

// IdentitiesPath is the administrators' list of identity links.
const IdentitiesPath = AdminPrefix + "/identities"

// AdminPrefix is the path prefix of the admin operations.
const AdminPrefix = iri.ExtensionPrefix + "/admin"

// ServicePath is the public read of the mode and overrides.
const ServicePath = iri.ExtensionPrefix + "/service"

// Operations lists every admin operation. A new one must be added to
// every surface: TestAdminSymmetry in cmd/htcondor-iri checks the REST
// routes, the CLI and the web interface's web/lib/adminOps.ts against
// this list.
var Operations = []Operation{
	{Name: OpSetMode, Summary: "Set the service mode: normal, read-only or maintenance",
		Method: "PUT", Path: AdminPrefix + "/mode", ID: "x-htcondor-setServiceMode",
		CLI: []string{"mode", "normal|read-only|maintenance"}, AuditType: AuditMode},
	{Name: OpOpenIncident, Summary: "Open an incident",
		Method: "POST", Path: AdminPrefix + "/incidents", ID: "x-htcondor-openIncident",
		CLI: []string{"incident", "open"}, AuditType: AuditIncident},
	{Name: OpUpdateIncident, Summary: "Change an incident",
		Method: "PATCH", Path: AdminPrefix + "/incidents/{incident_id}", ID: "x-htcondor-updateIncident",
		CLI: []string{"incident", "update"}, AuditType: AuditIncident},
	{Name: OpResolveIncident, Summary: "Resolve an incident",
		Method: "POST", Path: AdminPrefix + "/incidents/{incident_id}/resolve", ID: "x-htcondor-resolveIncident",
		CLI: []string{"incident", "resolve"}, AuditType: AuditIncident},
	{Name: OpAddEvent, Summary: "Record a resource's status change",
		Method: "POST", Path: AdminPrefix + "/events", ID: "x-htcondor-addEvent",
		CLI: []string{"event", "add"}, AuditType: AuditEvent},
	{Name: OpSetResourceStatus, Summary: "Override a resource's current status",
		Method: "PUT", Path: AdminPrefix + "/resources/{resource_id}/status", ID: "x-htcondor-setResourceStatus",
		CLI: []string{"resource", "status"}, AuditType: AuditResourceStatus},
	{Name: OpClearResourceStatus, Summary: "Clear a resource's status override",
		Method: "DELETE", Path: AdminPrefix + "/resources/{resource_id}/status", ID: "x-htcondor-clearResourceStatus",
		CLI: []string{"resource", "clear"}, AuditType: AuditResourceStatus},
	{Name: OpLinkIdentity, Summary: "Link an external identity to an account",
		Method: "POST", Path: IdentitiesPath, ID: "x-htcondor-linkIdentity",
		CLI: []string{"identity", "link"}, AuditType: AuditLinked},
	{Name: OpUnlinkIdentity, Summary: "Remove an identity link",
		Method: "DELETE", Path: IdentitiesPath + "/{link_id}", ID: "x-htcondor-unlinkIdentity",
		CLI: []string{"identity", "unlink"}, AuditType: AuditUnlinked},
}

// operation returns the registry entry of name; it panics for a name not
// in the registry, a programming error.
func operation(name string) Operation {
	for _, o := range Operations {
		if o.Name == name {
			return o
		}
	}
	panic("admin: no operation " + name)
}
