package admin

// JSON schemas of the REST bodies, for the served OpenAPI document.

import "github.com/bbockelm/htcondor-iri/identity"

func obj(required []string, props map[string]any) map[string]any {
	o := map[string]any{"type": "object", "additionalProperties": false, "properties": props}
	if len(required) > 0 {
		r := make([]any, len(required))
		for i, k := range required {
			r[i] = k
		}
		o["required"] = r
	}
	return o
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

func dateTime(desc string) map[string]any {
	return map[string]any{"type": "string", "format": "date-time", "description": desc}
}

func nullableDateTime(desc string) map[string]any {
	return map[string]any{"type": []any{"string", "null"}, "format": "date-time", "description": desc}
}

func enum(desc string, values ...string) map[string]any {
	e := make([]any, len(values))
	for i, v := range values {
		e[i] = v
	}
	return map[string]any{"type": "string", "enum": e, "description": desc}
}

var (
	statusEnum = []string{"up", "degraded", "down", "unknown"}

	viewSchema = map[string]any{
		"type":     "object",
		"required": []any{"mode", "message", "until", "since", "resource_status_overrides"},
		"properties": map[string]any{
			"mode":        enum("The service mode.", "normal", "read-only", "maintenance"),
			"message":     str("Why, from the administrator."),
			"until":       nullableDateTime("When the mode ends by itself."),
			"since":       nullableDateTime("When the mode was set."),
			"incident_id": str("The incident maintenance opened."),
			"resource_status_overrides": map[string]any{"type": "array", "items": obj(nil, map[string]any{
				"resource_id":   str("The resource."),
				"resource_name": str("Its configured name."),
				"status":        enum("Its status while overridden.", statusEnum...),
				"reason":        str("Why."),
				"since":         dateTime("When it was set."),
			})},
		},
	}

	incidentSchema = obj(nil, map[string]any{
		"id":            str("The incident's id; GET /api/v2/status/incidents/{id} shows it."),
		"name":          str(""),
		"description":   str(""),
		"status":        enum("", statusEnum...),
		"type":          enum("", "planned", "unplanned", "reservation"),
		"resolution":    enum("", "unresolved", "completed", "extended", "cancelled", "pending"),
		"start":         dateTime(""),
		"end":           nullableDateTime("Open-ended when null."),
		"last_modified": dateTime(""),
		"resource_ids":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
	})

	eventSchema = obj(nil, map[string]any{
		"id":            str("The event's id; GET /api/v2/status/events/{id} shows it."),
		"name":          str(""),
		"description":   str(""),
		"status":        enum("", statusEnum...),
		"occurred_at":   dateTime(""),
		"last_modified": dateTime(""),
		"resource_id":   str(""),
		"incident_id":   str(""),
	})

	resourcesField = map[string]any{"type": "array", "items": map[string]any{"type": "string"},
		"description": "Affected resources, by configured name or id."}

	requestSchemas = map[string]map[string]any{
		OpSetMode: obj([]string{"mode"}, map[string]any{
			"mode":    enum("", "normal", "read-only", "maintenance"),
			"message": str("Why; read-only and maintenance only. Shown to users and in refusals."),
			"until":   dateTime("When the mode ends by itself (normal again, a maintenance incident resolved); read-only and maintenance only. Sent as Retry-After."),
		}),
		OpOpenIncident: obj([]string{"name", "resources"}, map[string]any{
			"name":        str(""),
			"description": str(""),
			"type":        enum("Default unplanned.", "planned", "unplanned", "reservation"),
			"status":      enum("The affected resources' status. Default down.", statusEnum...),
			"resolution":  enum("Default pending for a planned incident that starts later, else unresolved.", "pending", "unresolved"),
			"start":       dateTime("Default now."),
			"end":         dateTime("Expected end; default open-ended."),
			"resources":   resourcesField,
		}),
		OpUpdateIncident: obj(nil, map[string]any{
			"name":        str(""),
			"description": str(""),
			"type":        enum("", "planned", "unplanned", "reservation"),
			"status":      enum("A change records an event for each affected resource.", statusEnum...),
			"resolution":  enum("Resolve closes an incident.", "pending", "unresolved", "extended"),
			"start":       dateTime(""),
			"end":         nullableDateTime("null: open-ended."),
			"resources":   resourcesField,
		}),
		OpResolveIncident: obj(nil, map[string]any{
			"resolution": enum("Default completed.", "completed", "cancelled"),
			"status":     enum("The resources' status once resolved. Default up.", statusEnum...),
			"end":        dateTime("Default now."),
		}),
		OpAddEvent: obj([]string{"resource", "status"}, map[string]any{
			"resource":    str("By configured name or id."),
			"status":      enum("", statusEnum...),
			"incident_id": str("The incident it belongs to."),
			"name":        str("Default: the incident's name."),
			"description": str(""),
			"occurred_at": dateTime("Default now."),
		}),
		OpSetResourceStatus: obj([]string{"status"}, map[string]any{
			"status": enum("", statusEnum...),
			"reason": str("Public, as incident descriptions are."),
		}),
		OpLinkIdentity: obj([]string{"user", "subject"}, map[string]any{
			"user":     str("The local account."),
			"provider": str("The provider (an IRI_AUTH_PROVIDERS entry with LINKS = true); this or issuer."),
			"issuer":   str("The external identity's issuer; this or provider."),
			"subject":  str("The external identity's subject."),
		}),
	}

	linkSchema = obj(nil, map[string]any{
		"id":          str("The link's id."),
		"issuer":      str("The external identity's issuer."),
		"subject":     str("Its subject."),
		"user":        str("The local account it maps to."),
		"provider":    str("The authentication provider it was linked through."),
		"via":         enum("How it was proved.", identity.ViaBrowser, identity.ViaToken, identity.ViaAdmin, identity.ViaProvisioned),
		"linked_at":   dateTime(""),
		"verified_at": dateTime("When the identity was last proved."),
		"linked_by":   str("The account that made the link."),
		"email":       str("The proof's email claim."),
		"name":        str("The proof's name claim."),
	})

	linkListSchema = obj(nil, map[string]any{
		"links": map[string]any{"type": "array", "items": linkSchema},
	})

	responseSchemas = map[string]map[string]any{
		OpLinkIdentity:        linkSchema,
		OpUnlinkIdentity:      linkSchema,
		OpSetMode:             viewSchema,
		OpOpenIncident:        incidentSchema,
		OpUpdateIncident:      incidentSchema,
		OpResolveIncident:     incidentSchema,
		OpAddEvent:            eventSchema,
		OpSetResourceStatus:   viewSchema,
		OpClearResourceStatus: viewSchema,
	}
)
